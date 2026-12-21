package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
)

func testProxy(t *testing.T, upstream http.HandlerFunc) *httputil.ReverseProxy {
	t.Helper()
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	config.EmbyServer = server.URL
	return newEmbyProxy(target)
}

func testLibraries(t *testing.T, libraries ...Library) {
	t.Helper()
	oldConfig, oldMap := config, libraryMap
	t.Cleanup(func() { config, libraryMap = oldConfig, oldMap })
	config = Config{Library: libraries, Hide: []string{"movies"}}
	libraryMap = make(map[string]Library)
	for _, lib := range libraries {
		libraryMap[HashNameToID(lib.Name)] = lib
	}
}

func TestOrdinaryItemsQueryPassesThrough(t *testing.T) {
	testLibraries(t, Library{Name: "Virtual"})
	const item = `{"Items":[{"Id":"1","Type":"Series","ServerId":"server"}],"TotalRecordCount":1}`
	const empty = `{"Items":[],"TotalRecordCount":0}`
	for _, tc := range []struct{ name, query, body string }{
		{"search", "SearchTerm=test&Recursive=true", item},
		{"empty favorites", "Filters=IsFavorite&IncludeItemTypes=Series", empty},
		{"favorite flag", "isfavorite=true", item},
		{"IDs", "ids=1&Limit=1", item},
		{"native library", "parentId=123", item},
		{"type filter", "IncludeItemTypes=Series", item},
		{"page", "StartIndex=10&Limit=10", item},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.RawQuery != tc.query {
					t.Errorf("upstream query = %q, want %q", r.URL.RawQuery, tc.query)
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("ETag", `"original"`)
				io.WriteString(w, tc.body)
			})
			got := httptest.NewRecorder()
			proxy.ServeHTTP(got, httptest.NewRequest("GET", "/emby/Users/user/Items?"+tc.query, nil))
			if got.Code != 200 || got.Body.String() != tc.body || got.Header().Get("ETag") != `"original"` {
				t.Fatalf("expected unchanged response, got %d %v %s", got.Code, got.Header(), got.Body)
			}
		})
	}
}

func TestHomeLibraryViews(t *testing.T) {
	testLibraries(t, Library{Name: "Virtual"}, Library{Name: "Virtual TV"})
	const body = `{"Items":[{"Id":"1","Type":"CollectionFolder","CollectionType":"movies","ServerId":"server"},{"Id":"2","Type":"CollectionFolder","ServerId":"server"}],"TotalRecordCount":2}`
	proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"original"`)
		io.WriteString(w, body)
	})
	for _, path := range []string{"/emby/Users/user/Views", "/Users/user/Items?SortBy=SortName&Recursive=false&Fields=PrimaryImageAspectRatio"} {
		t.Run(path, func(t *testing.T) {
			got := httptest.NewRecorder()
			proxy.ServeHTTP(got, httptest.NewRequest("GET", path, nil))
			var result struct {
				Items            []struct{ ID, ServerID string }
				TotalRecordCount int
			}
			if err := json.Unmarshal(got.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if got.Code != 200 || len(result.Items) != 3 || result.TotalRecordCount != 3 || result.Items[0].ID != HashNameToID("Virtual") || result.Items[0].ServerID != "server" || result.Items[2].ID != "2" || got.Header().Get("ETag") != "" {
				t.Fatalf("unexpected view response: %d %v %s", got.Code, got.Header(), got.Body)
			}
		})
	}
}

func TestUnrecognizedViewsPassThrough(t *testing.T) {
	testLibraries(t, Library{Name: "Virtual"})
	for _, tc := range []struct {
		name, path, body, encoding string
		status                     int
	}{
		{"ordinary root items", "Items", `{"Items":[{"Type":"Series","ServerId":"server"}]}`, "", 200},
		{"missing context", "Views", `{"Items":[{"Type":"CollectionFolder"}]}`, "", 200},
		{"empty views", "Views", `{"Items":[],"TotalRecordCount":0}`, "gzip", 200},
		{"invalid JSON", "Views", `not-json`, "gzip", 200},
		{"unrecognized encoding", "Views", `unrecognized`, "unknown", 200},
		{"unavailable views", "Views", `{"Items":[]}`, "", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			if tc.encoding == "gzip" {
				var compressed bytes.Buffer
				zw := gzip.NewWriter(&compressed)
				zw.Write(body)
				zw.Close()
				body = compressed.Bytes()
			}
			proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				w.WriteHeader(tc.status)
				w.Write(body)
			})
			got := httptest.NewRecorder()
			req := httptest.NewRequest("GET", "/emby/Users/user/"+tc.path, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			proxy.ServeHTTP(got, req)
			if got.Code != tc.status || got.Header().Get("Content-Encoding") != tc.encoding || !bytes.Equal(got.Body.Bytes(), body) {
				t.Fatalf("unexpected response: %d, encoding %q, %q", got.Code, got.Header().Get("Content-Encoding"), got.Body.Bytes())
			}
		})
	}
}

func TestViewsWithExternalContent(t *testing.T) {
	testLibraries(t, Library{Name: "Virtual"})
	const body = `{"Items":[{"Id":"channel","Type":"Channel","ServerId":"server"},{"Id":"movies","Type":"CollectionFolder","CollectionType":"movies","ServerId":"server"}],"TotalRecordCount":2}`
	proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	})
	got := httptest.NewRecorder()
	proxy.ServeHTTP(got, httptest.NewRequest("GET", "/emby/Users/user/Views?IncludeExternalContent=true", nil))
	var result struct {
		Items []struct{ ID string }
	}
	err := json.Unmarshal(got.Body.Bytes(), &result)
	if err != nil || len(result.Items) != 2 || result.Items[0].ID != HashNameToID("Virtual") || result.Items[1].ID != "channel" {
		t.Fatalf("external views were not preserved: %v %s", err, got.Body)
	}
}

func TestVirtualItemsAuthenticationAndPagination(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		for key, want := range map[string]string{"api_key": "test-key", "ParentId": "real-id", "StartIndex": "2", "Limit": "5"} {
			if got := q.Get(key); got != want {
				t.Errorf("%s = %q, want %q", key, got, want)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"Items":[],"TotalRecordCount":0}`))
	}))
	defer server.Close()
	oldConfig, oldMap := config, libraryMap
	defer func() { config, libraryMap = oldConfig, oldMap }()
	config = Config{EmbyServer: server.URL}
	libraryMap = map[string]Library{"virtual-id": {Source: LibrarySource{Type: sourceCollectionMembers, ID: "real-id"}}}
	req := httptest.NewRequest("GET", "/emby/Users/user/Items?ParentId=virtual-id&api_key=test-key&StartIndex=2&Limit=5", nil)
	resp := &http.Response{Request: req, Header: http.Header{}}
	if err := hookDetails(resp); err != nil {
		t.Fatal(err)
	}
}

func TestIdsDetailQueryPassesThrough(t *testing.T) {
	body := `{"Items":[{"Id":"68911","Name":"两京十五日"}]}`
	req := httptest.NewRequest("GET", "/emby/Users/user/Items?Ids=68911&Limit=1&Fields=ProductionYear,ProviderIds", nil)
	resp := &http.Response{Request: req, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
	if err := hookDetails(resp); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte(body)) {
		t.Fatalf("response body changed: got %s, want %s", got, body)
	}
}

func TestVirtualItemsUpstreamFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"Items":[]}`))
	}))
	defer server.Close()
	oldConfig, oldMap := config, libraryMap
	defer func() { config, libraryMap = oldConfig, oldMap }()
	config = Config{EmbyServer: server.URL}
	libraryMap = map[string]Library{"virtual-id": {Source: LibrarySource{Type: sourceCollectionMembers, ID: "real-id"}}}
	req := httptest.NewRequest("GET", "/emby/Users/user/Items?ParentId=virtual-id", nil)
	if err := hookDetails(&http.Response{Request: req, Header: http.Header{}}); err == nil {
		t.Fatal("expected upstream failure instead of null response")
	}
	_, err := doGetJSON(context.Background(), server.URL, url.Values{}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("expected HTTP 503 error, got %v", err)
	}
}

func TestVirtualItemsPreserveQuery(t *testing.T) {
	lib := Library{Name: "Virtual tag", Source: LibrarySource{Type: sourceLibrary, ID: "real-library", Filter: &SourceFilter{Type: "tag", ID: "tag-1"}}}
	testLibraries(t, lib)
	parentID := HashNameToID(lib.Name)
	proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		switch {
		case query.Get("parentid") == parentID:
			w.Header().Set("ETag", `"old"`)
			http.Error(w, "original missing item", http.StatusNotFound)
		case query.Get("TagIds") == "tag-1":
			for k, want := range map[string]string{
				"SearchTerm": "film", "IncludeItemTypes": "Movie", "Recursive": "true",
				"ParentId": "real-library", "GenreIds": "genre-2", "GroupItemsIntoCollections": "false",
				"EnableImages": "false", "EnableUserData": "false", "StartIndex": "0", "Limit": "5",
				"Fields": "ProviderIds", "Filters": "IsFavorite", "SortBy": "SortName", "api_key": "test-query-key",
			} {
				if got := query.Get(k); got != want {
					t.Errorf("%s = %q, want %q", k, got, want)
				}
			}
			if r.Header.Get("X-Emby-Token") != "test-header-key" || r.Header.Get("Authorization") != "Bearer test-bearer-key" ||
				r.Header.Get("Cookie") != "session=test-cookie" {
				t.Error("original authentication headers were not forwarded")
			}
			io.WriteString(w, `{"Items":[],"TotalRecordCount":0}`)
		default:
			t.Error("request did not use the virtual library selector")
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	})
	var messages bytes.Buffer
	logger := log.StandardLogger()
	oldOut, oldLevel := logger.Out, logger.GetLevel()
	logger.SetOutput(&messages)
	logger.SetLevel(log.DebugLevel)
	t.Cleanup(func() {
		logger.SetOutput(oldOut)
		logger.SetLevel(oldLevel)
	})
	path := "/emby/Users/user/Items?parentid=" + parentID + "&tagids=tag-1&genreids=genre-2&recursive=false&GroupItemsIntoCollections=true&searchterm=film&includeitemtypes=Movie" +
		"&enableImages=false&enableuserdata=false&startindex=0&limit=5&fields=ProviderIds&filters=IsFavorite&sortby=SortName&api_key=test-query-key"
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("X-Emby-Token", "test-header-key")
	req.Header.Set("Authorization", "Bearer test-bearer-key")
	req.Header.Set("Cookie", "session=test-cookie")
	got := httptest.NewRecorder()
	proxy.ServeHTTP(got, req)
	if got.Code != http.StatusOK || got.Body.String() != `{"Items":[],"TotalRecordCount":0}` || got.Header().Get("ETag") != "" {
		t.Fatalf("unexpected response: %d %v %s", got.Code, got.Header(), got.Body)
	}
	for _, secret := range []string{"test-query-key", "test-header-key", "test-bearer-key", "test-cookie"} {
		if strings.Contains(messages.String(), secret) {
			t.Fatal("logs contain test credentials")
		}
	}
	for _, field := range []string{"initial_headers_ms=", "lookup_ms=", "rewrite_ms=", "total_headers_ms="} {
		if !strings.Contains(messages.String(), field) {
			t.Errorf("missing timing field %q", field)
		}
	}
}

func TestVirtualBrowseKeepsEmptyFilteredResult(t *testing.T) {
	lib := Library{Name: "Virtual", Source: LibrarySource{Type: sourceCollectionMembers, ID: "real"}, CollectionType: collectionMovies}
	testLibraries(t, lib)
	id := HashNameToID(lib.Name)
	const body = `{"Items":[],"TotalRecordCount":0}`
	proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("ParentId") == id {
			http.NotFound(w, r)
			return
		}
		if q.Get("ParentId") != lib.Source.ID || q.Get("IncludeItemTypes") != "Series" ||
			q.Get("Ids") != "series-id" || q.Get("Recursive") != "false" ||
			q.Get("GroupItemsIntoCollections") != "false" || q.Get("StartIndex") != "0" || q.Get("Limit") != "50" {
			t.Errorf("unexpected query: %v", q)
		}
		io.WriteString(w, body)
	})
	got := httptest.NewRecorder()
	path := "/emby/Users/user/Items?ParentId=" + id + "&Ids=series-id&StartIndex=0&Limit=50&Recursive=true&IncludeItemTypes=Series"
	proxy.ServeHTTP(got, httptest.NewRequest(http.MethodGet, path, nil))
	if got.Code != http.StatusOK || got.Body.String() != body {
		t.Fatalf("response = %d %s, want %s", got.Code, got.Body, body)
	}
}

func TestVirtualSourceFilterRejectsConflicts(t *testing.T) {
	lib := Library{Name: "Virtual", CollectionType: collectionMovies, Source: LibrarySource{
		Type: sourceLibrary, ID: "real", Filter: &SourceFilter{Type: "studio", ID: "studio-1"},
	}}
	testLibraries(t, lib)
	id := HashNameToID(lib.Name)
	proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ParentId") != id {
			t.Error("conflicting filter triggered an upstream lookup")
		}
		http.NotFound(w, r)
	})
	for _, path := range []string{"/Items", "/Items/Latest"} {
		for _, query := range []string{"StudioIds=studio-2", "studioids=studio-1,studio-2", "StudioIds=studio-1&studioids=studio-2", "StudioIds=studio-1&StudioIds=studio-2", "StudioIds="} {
			got := httptest.NewRecorder()
			proxy.ServeHTTP(got, httptest.NewRequest(http.MethodGet, "/emby/Users/user"+path+"?ParentId="+id+"&"+query, nil))
			if got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "conflicts") {
				t.Errorf("%s with %s: HTTP %d %s", path, query, got.Code, got.Body)
			}
		}
	}
}

func TestVirtualSeriesKeepNativeIdentity(t *testing.T) {
	lib := Library{Name: "Virtual TV", CollectionType: collectionTVShows, Source: LibrarySource{Type: sourceLibrary, ID: "real"}}
	testLibraries(t, lib)
	id := HashNameToID(lib.Name)
	const series = `{"Type":"Series","Id":"123","UserData":{"PlaybackPositionTicks":8241,"IsFavorite":true,"Played":true},"ImageTags":{"Primary":"original"}}`
	items := `{"Items":[` + series + `],"TotalRecordCount":1}`
	fixtures := map[string]string{
		"/emby/Users/user/Items?ParentId=real&Recursive=true":                items,
		"/emby/Users/user/Items/123":                                         series,
		"/emby/Shows/123/Seasons?UserId=user":                                `{"Items":[{"Type":"Season","Id":"124"}]}`,
		"/emby/Shows/123/Episodes?SeasonId=124&UserId=user":                  `{"Items":[{"Type":"Episode","Id":"125"}]}`,
		"/emby/Users/user/Items?ParentId=124&GroupItemsIntoCollections=true": `{"Items":[{"Type":"Episode","Id":"125"}]}`,
	}
	proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ParentId") == id {
			http.NotFound(w, r)
			return
		}
		if body, ok := fixtures[r.URL.RequestURI()]; ok {
			io.WriteString(w, body)
			return
		}
		q := r.URL.Query()
		if r.URL.Path == "/emby/Users/user/Items" && q.Get("ParentId") == "real" &&
			q.Get("Recursive") == "true" && q.Get("IncludeItemTypes") == "Series" && q.Get("GroupItemsIntoCollections") == "false" {
			io.WriteString(w, items)
			return
		}
		t.Errorf("unexpected upstream path %s", r.URL.RequestURI())
		http.NotFound(w, r)
	})
	fixtures["/emby/Users/user/Items?ParentId="+id] = items
	for path, want := range fixtures {
		got := httptest.NewRecorder()
		proxy.ServeHTTP(got, httptest.NewRequest(http.MethodGet, path, nil))
		var wantJSON, gotJSON any
		if err := json.Unmarshal([]byte(want), &wantJSON); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(got.Body.Bytes(), &gotJSON); got.Code != http.StatusOK || err != nil || !reflect.DeepEqual(gotJSON, wantJSON) {
			t.Errorf("%s: HTTP %d body %s, want %s", path, got.Code, got.Body, want)
		}
	}
}

func TestVirtualBrowseDefaultsToConfiguredMediaType(t *testing.T) {
	for _, tc := range []struct {
		sourceType, collectionType, query, wantFilter, wantRecursive, wantItem string
	}{
		{sourceCollectionMembers, collectionTVShows, "", "Series", "false", "Series"},
		{sourceCollectionMembers, collectionTVShows, "&IncludeItemTypes=Series&Recursive=true", "Series", "false", "Series"},
		{sourceLibrary, collectionTVShows, "&Recursive=false", "Series", "true", "Series"},
		{sourceLibrary, collectionMovies, "", "Movie", "true", "Movie"},
		{sourceCollectionMembers, collectionMixed, "&Recursive=true", defaultVirtualTypes, "false", "Episode"},
		{sourceCollectionMembers, collectionTVShows, "&IncludeItemTypes=Episode&Recursive=true", "Episode", "false", "Episode"},
	} {
		t.Run(tc.sourceType+"/"+tc.collectionType+tc.query, func(t *testing.T) {
			lib := Library{Name: "Virtual", Source: LibrarySource{Type: tc.sourceType, ID: "real"}, CollectionType: tc.collectionType}
			testLibraries(t, lib)
			id := HashNameToID(lib.Name)
			proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("ParentId") == id {
					http.NotFound(w, r)
					return
				}
				q := r.URL.Query()
				if got := q.Get("IncludeItemTypes"); got != tc.wantFilter {
					t.Errorf("IncludeItemTypes = %q, want %q", got, tc.wantFilter)
				}
				if got := q.Get("Recursive"); got != tc.wantRecursive {
					t.Errorf("Recursive = %q, want %q", got, tc.wantRecursive)
				}
				io.WriteString(w, `{"Items":[{"Type":"`+tc.wantItem+`"}]}`)
			})
			got := httptest.NewRecorder()
			proxy.ServeHTTP(got, httptest.NewRequest(http.MethodGet, "/emby/Users/user/Items?ParentId="+id+tc.query, nil))
			if got.Code != http.StatusOK || got.Body.String() != `{"Items":[{"Type":"`+tc.wantItem+`"}]}` {
				t.Fatalf("unexpected response: %d %s", got.Code, got.Body)
			}
		})
	}
}

func TestVirtualLibraryMetadataUsesConfiguredType(t *testing.T) {
	libs := []Library{
		{Name: "TV", CollectionType: collectionTVShows},
		{Name: "Movies", CollectionType: collectionMovies},
		{Name: "Mixed", CollectionType: collectionMixed},
	}
	wantSubviews := [][]string{
		{"series", "studios", "genres", "episodes", "series", "folders"},
		{"movies", "folders"},
		{"folders"},
	}
	testLibraries(t, libs...)
	proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/Views") {
			io.WriteString(w, `{"Items":[{"Id":"1","Type":"CollectionFolder","ServerId":"server"}]}`)
			return
		}
		http.NotFound(w, r)
	})
	home := httptest.NewRecorder()
	proxy.ServeHTTP(home, httptest.NewRequest(http.MethodGet, "/emby/Users/user/Views", nil))
	type libraryDTO struct {
		CollectionType *string
		Subviews       []string
	}
	var views struct{ Items []libraryDTO }
	if err := json.Unmarshal(home.Body.Bytes(), &views); err != nil || len(views.Items) != len(libs)+1 {
		t.Fatalf("invalid library view response: %d %v", home.Code, err)
	}
	for i, lib := range libs {
		detail := httptest.NewRecorder()
		proxy.ServeHTTP(detail, httptest.NewRequest(http.MethodGet, "/emby/Users/user/Items/"+HashNameToID(lib.Name), nil))
		var item libraryDTO
		if err := json.Unmarshal(detail.Body.Bytes(), &item); detail.Code != 200 || err != nil {
			t.Fatalf("invalid virtual detail: %d %v", detail.Code, err)
		}
		for _, value := range []*string{views.Items[i].CollectionType, item.CollectionType} {
			if lib.CollectionType == collectionMixed && value != nil ||
				lib.CollectionType != collectionMixed && (value == nil || *value != lib.CollectionType) {
				t.Errorf("incorrect type for %s: %v", lib.Name, value)
			}
		}
		if item.Subviews == nil || !slices.Equal(item.Subviews, wantSubviews[i]) {
			t.Errorf("Subviews for %s = %#v, want %v", lib.Name, item.Subviews, wantSubviews[i])
		}
		if views.Items[i].Subviews != nil {
			t.Errorf("unexpected Subviews in library view for %s: %v", lib.Name, views.Items[i].Subviews)
		}
	}
}

func TestLoadConfigRequiresLibraryType(t *testing.T) {
	if _, err := LoadConfig("example.yaml"); err != nil {
		t.Fatalf("example configuration is invalid: %v", err)
	}
	for _, field := range []string{"", "    collection_type: invalid\n"} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("library:\n  - name: Example\n"+field), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "collection_type") {
			t.Fatalf("expected configuration type error, got %v", err)
		}
	}
}

func TestLoadConfigValidatesLibrarySource(t *testing.T) {
	const prefix = "library:\n  - name: Example\n    collection_type: movies\n"
	for _, test := range []struct {
		name, fields, want string
	}{
		{"missing source", "", "source.type"},
		{"legacy fields", "    resource_id: 12\n    resource_type: collection\n", "replace resource_id and resource_type"},
		{"legacy field with source", "    resource_id: null\n    source: {type: library, id: 12}\n", "replace resource_id and resource_type"},
		{"unknown source", "    source: {type: collection, id: 12}\n", "source.type"},
		{"missing native ID", "    source: {type: library}\n", "source.id"},
		{"collection filter", "    source: {type: collection_members, id: 12, filter: {type: tag, id: 34}}\n", "source.filter"},
		{"invalid filter type", "    source: {type: library, id: 12, filter: {type: actor, id: 34}}\n", "source.filter.type"},
		{"missing filter ID", "    source: {type: library, id: 12, filter: {type: tag}}\n", "source.filter.id"},
		{"multiple filter IDs", "    source: {type: library, id: 12, filter: {type: tag, id: '34,56'}}\n", "source.filter.id"},
		{"unknown source field", "    source: {type: library, id: 12, fitler: {type: tag, id: 34}}\n", "fitler"},
		{"native source", "    source: {type: library, id: 12}\n", ""},
		{"filtered native source", "    source: {type: library, id: 12, filter: {type: studio, id: 34}}\n", ""},
		{"collection source", "    source: {type: collection_members, id: 12}\n", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(prefix+test.fields), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadConfig(path)
			switch {
			case test.want == "" && err != nil:
				t.Fatal(err)
			case test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)):
				t.Fatalf("LoadConfig error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestVirtualLookupStopsWhenRequestEnds(t *testing.T) {
	lib := Library{Name: "Virtual", Source: LibrarySource{Type: sourceCollectionMembers, ID: "real"}}
	testLibraries(t, lib)
	for _, tc := range []struct {
		name   string
		cancel bool
		want   int
	}{
		{"client canceled", true, http.StatusBadGateway},
		{"upstream deadline", false, http.StatusGatewayTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookupStarted := make(chan struct{})
			upstreamCanceled := make(chan struct{})
			proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("ParentId") != "real" {
					http.NotFound(w, r)
					return
				}
				close(lookupStarted)
				select {
				case <-r.Context().Done():
					close(upstreamCanceled)
				case <-time.After(virtualLookupTimeout + 4*time.Second):
					t.Error("second lookup outlived its deadline")
				}
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				go func() {
					select {
					case <-lookupStarted:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			path := "/emby/Users/user/Items?ParentId=" + HashNameToID(lib.Name) + "&api_key=timing-test-key"
			req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
			got := httptest.NewRecorder()
			proxy.ServeHTTP(got, req)
			if got.Code != tc.want {
				t.Fatalf("status = %d, want %d", got.Code, tc.want)
			}
			select {
			case <-upstreamCanceled:
			case <-time.After(2 * time.Second):
				t.Fatal("second lookup did not cancel the request to Emby")
			}
		})
	}
}

func TestVirtualLatestResponse(t *testing.T) {
	lib := Library{Name: "Virtual", Source: LibrarySource{Type: sourceCollectionMembers, ID: "real"}}
	testLibraries(t, lib)
	parentID := HashNameToID(lib.Name)
	for _, tc := range []struct {
		name, body, wantPlayed string
		initial, second, want  int
	}{
		{"empty", `{"Items":[]}`, "true", 404, 200, 200},
		{"default unplayed", `{"Items":[]}`, "false", 200, 200, 200},
		{"initial denied", "", "", 401, 200, 401},
		{"requery denied", "", "true", 404, 403, 403},
		{"requery unauthorized", "", "true", 404, 401, 401},
		{"unavailable", "", "true", 404, 503, 502},
		{"missing Items", `{"TotalRecordCount":0}`, "true", 200, 200, 502},
		{"null Items", `{"Items":null}`, "true", 200, 200, 502},
		{"nonobject Items", `{"Items":[null]}`, "true", 200, 200, 502},
		{"invalid JSON", "invalid", "true", 200, 200, 502},
		{"invalid trailing data", `{"Items":[]} invalid`, "true", 200, 200, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if strings.HasSuffix(r.URL.Path, "/Latest") {
					w.WriteHeader(tc.initial)
					io.WriteString(w, "original upstream response")
					return
				}
				if tc.wantPlayed == "" {
					t.Error("initial authentication error triggered a requery")
				}
				for key, want := range map[string]string{"ParentId": "real", "IsPlayed": tc.wantPlayed, "EnableUserData": "false",
					"Recursive": "false", "SortBy": "DateLastContentAdded,DateCreated,SortName", "SortOrder": "Descending"} {
					if q.Get(key) != want {
						t.Errorf("%s was not forwarded correctly: %q", key, q.Get(key))
					}
				}
				if q.Has("GroupItems") || q.Get("GroupItemsIntoCollections") != "false" {
					t.Error("Latest did not disable grouping on the Items endpoint")
				}
				if tc.second == 401 {
					w.Header().Set("WWW-Authenticate", `Emby realm="test"`)
				}
				w.WriteHeader(tc.second)
				io.WriteString(w, tc.body)
			})
			path := "/emby/Users/user/Items/Latest?parentid=" + parentID + "&EnableUserData=false&Recursive=true&GroupItems=true&GroupItemsIntoCollections=true"
			if tc.wantPlayed != "false" {
				path += "&isplayed=true"
			}
			got := httptest.NewRecorder()
			proxy.ServeHTTP(got, httptest.NewRequest(http.MethodGet, path, nil))
			if got.Code != tc.want {
				t.Fatalf("status = %d, want %d; body %s", got.Code, tc.want, got.Body)
			}
			if tc.want == 200 && (got.Body.String() != "[]" || got.Header().Get("Content-Type") != "application/json") {
				t.Fatalf("invalid empty Latest response: %v %s", got.Header(), got.Body)
			}
			if tc.initial == 401 && got.Body.String() != "original upstream response" {
				t.Fatal("initial authentication error was changed")
			}
			if tc.second == 401 && got.Header().Get("WWW-Authenticate") != `Emby realm="test"` {
				t.Fatal("upstream authentication challenge was lost")
			}
		})
	}
}

func TestVirtualLookupDoesNotFallBackToInstanceKey(t *testing.T) {
	const (
		instanceKey = "configured-instance-key"
		clientToken = "restricted-client-token"
	)
	lib := Library{Name: "Virtual", Source: LibrarySource{Type: sourceLibrary, ID: "real"}}
	testLibraries(t, lib)
	config.EmbyApiKey = instanceKey
	id := HashNameToID(lib.Name)
	for _, endpoint := range []string{"/Items", "/Items/Latest", "/Sections/latestmedia_" + id + "/Items"} {
		for _, tc := range []struct {
			name, token string
			status      int
		}{
			{"no client credentials", "", http.StatusUnauthorized},
			{"restricted client", clientToken, http.StatusForbidden},
		} {
			t.Run(endpoint+"/"+tc.name, func(t *testing.T) {
				var calls atomic.Int32
				proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					query := r.URL.Query()
					if strings.Contains(r.URL.RawQuery, instanceKey) || strings.Contains(fmt.Sprint(r.Header), instanceKey) {
						t.Error("instance credential was sent in a user request")
						io.WriteString(w, `{"Items":[{"Id":"restricted-item"}]}`)
						return
					}
					if got := r.Header.Get("X-Emby-Token"); got != tc.token {
						t.Error("client token differs")
					}
					if strings.Contains(r.URL.Path, "/Sections/latestmedia_"+id+"/Items") {
						w.WriteHeader(http.StatusInternalServerError)
						io.WriteString(w, "synthetic section lookup failed")
						return
					}
					if query.Get("ParentId") == id {
						http.NotFound(w, r)
						return
					}
					if query.Get("ParentId") != "real" || !strings.HasSuffix(r.URL.Path, "/Items") {
						t.Error("unexpected source query")
					}
					w.WriteHeader(tc.status)
				})
				reqPath := "/emby/Users/user" + endpoint
				if !strings.Contains(endpoint, "/Sections/") {
					reqPath += "?ParentId=" + id
				}
				req := httptest.NewRequest(http.MethodGet, reqPath, nil)
				if tc.token != "" {
					req.Header.Set("X-Emby-Token", tc.token)
				}
				got := httptest.NewRecorder()
				proxy.ServeHTTP(got, req)
				if got.Code != tc.status || calls.Load() != 2 {
					t.Errorf("status = %d, upstream requests = %d; want %d and 2", got.Code, calls.Load(), tc.status)
				}
			})
		}
	}

	t.Run("daily_picks empty or filtered still verifies client auth", func(t *testing.T) {
		dailyPicksCacheMu.Lock()
		dailyPicksCache = map[string]dailyPicksCacheEntry{}
		dailyPicksCacheMu.Unlock()

		dailyLib := Library{Name: "DailyAuth", Source: LibrarySource{Type: sourceDailyPicks, ID: "rule_empty"}}
		testLibraries(t, dailyLib)
		config.EmbyApiKey = instanceKey
		dailyID := HashNameToID(dailyLib.Name)

		proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/emby/DailyPicks/UserPicks" {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"RuleId":"rule_empty","ItemIds":[]}`)
				return
			}
			if strings.Contains(r.URL.Path, "/Sections/latestmedia_"+dailyID+"/Items") {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if strings.Contains(r.URL.RawQuery, instanceKey) || strings.Contains(fmt.Sprint(r.Header), instanceKey) {
				t.Error("instance key leaked to user items auth check")
			}
			w.Header().Set("WWW-Authenticate", `Emby realm="test"`)
			w.WriteHeader(http.StatusForbidden)
		})

		req := httptest.NewRequest(http.MethodGet, "/emby/Users/userA/Sections/latestmedia_"+dailyID+"/Items?Ids=999", nil)
		req.Header.Set("X-Emby-Token", clientToken)
		got := httptest.NewRecorder()
		proxy.ServeHTTP(got, req)
		if got.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403; body = %s", got.Code, got.Body.String())
		}
	})
}

func TestVirtualResourceResponseBoundary(t *testing.T) {
	imagePath := filepath.Join(t.TempDir(), "cover.png")
	image := []byte("\x89PNG\r\n\x1a\n")
	if err := os.WriteFile(imagePath, image, 0o600); err != nil {
		t.Fatal(err)
	}
	lib := Library{Name: "Virtual", Image: imagePath, Source: LibrarySource{Type: sourceCollectionMembers, ID: "real"}}
	testLibraries(t, lib)
	id := HashNameToID(lib.Name)
	const upstreamBody = "original upstream response"
	for _, tc := range []struct {
		name, method, path string
		upstream, want     int
	}{
		{"prefixed cover", "GET", "/emby/Items/" + id + "/Images/Primary", 404, 200},
		{"unprefixed cover", "GET", "/Items/" + id + "/Images/Primary", 404, 200},
		{"cover head", "HEAD", "/emby/Items/" + id + "/Images/Primary", 404, 200},
		{"virtual cover upstream error", "GET", "/emby/Items/" + id + "/Images/Primary", 500, 200},
		{"virtual cover head upstream error", "HEAD", "/emby/Items/" + id + "/Images/Primary", 500, 200},
		{"native cover upstream error", "GET", "/Items/12/Images/Primary?Tag=" + id, 500, 500},
		{"native cover with foreign tag", "GET", "/emby/Items/12/Images/Primary?Tag=" + id, 200, 200},
		{"cover delete", "DELETE", "/Items/" + id + "/Images/Primary?Tag=" + id, 404, 404},
		{"cover delete upstream error", "DELETE", "/Items/" + id + "/Images/Primary", 500, 500},
		{"denied cover", "GET", "/Items/" + id + "/Images/Primary", 401, 401},
		{"forbidden cover", "GET", "/Items/" + id + "/Images/Primary", 403, 403},
		{"virtual detail upstream error", "GET", "/emby/Users/user/Items/" + id, 500, 500},
		{"virtual detail", "GET", "/emby/Users/user/Items/" + id, 404, 200},
		{"denied detail", "GET", "/emby/Users/user/Items/" + id, 403, 403},
		{"denied virtual list", "GET", "/emby/Users/user/Items?ParentId=" + id, 403, 403},
		{"native Latest", "GET", "/emby/Users/user/Items/Latest?ParentId=123&GroupItems=true", 200, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.RequestURI() != tc.path {
					t.Error("unexpected requery")
				}
				w.Header().Set("X-Upstream", "original")
				w.WriteHeader(tc.upstream)
				io.WriteString(w, upstreamBody)
			})
			got := httptest.NewRecorder()
			proxy.ServeHTTP(got, httptest.NewRequest(tc.method, tc.path, nil))
			if got.Code != tc.want {
				t.Fatalf("status = %d, want %d; body %s", got.Code, tc.want, got.Body)
			}
			switch {
			case tc.upstream == tc.want:
				if got.Body.String() != upstreamBody || got.Header().Get("X-Upstream") != "original" {
					t.Fatal("original response changed")
				}
			case strings.Contains(tc.path, "/Images/"):
				if got.Header().Get("Content-Type") != "image/png" || got.Header().Get("Content-Length") != "8" {
					t.Fatalf("invalid cover headers: %v", got.Header())
				}
				if tc.method == "HEAD" && got.Body.Len() != 0 || tc.method == "GET" && !bytes.Equal(got.Body.Bytes(), image) {
					t.Fatal("unexpected cover body")
				}
			default:
				var result struct{ ID, Name string }
				if err := json.Unmarshal(got.Body.Bytes(), &result); err != nil || result.ID != id || result.Name != lib.Name {
					t.Fatalf("unexpected virtual detail: %v %s", err, got.Body)
				}
			}
		})
	}
}

func TestDailyPicksVirtualLibrary(t *testing.T) {
	lib := Library{
		Name:           "为你推荐",
		CollectionType: collectionMixed,
		Source:         LibrarySource{Type: sourceDailyPicks, ID: "today001"},
	}
	if err := lib.validate(); err != nil {
		t.Fatalf("expected valid daily_picks library, got %v", err)
	}
	invalid := Library{
		Name:           "Bad Daily",
		CollectionType: collectionMixed,
		Source:         LibrarySource{Type: sourceDailyPicks, ID: "today001", Filter: &SourceFilter{Type: "tag", ID: "1"}},
	}
	if err := invalid.validate(); err == nil {
		t.Fatal("expected error for filter on daily_picks source")
	}

	// Reset cache before test
	dailyPicksCacheMu.Lock()
	dailyPicksCache = map[string]dailyPicksCacheEntry{}
	dailyPicksCacheMu.Unlock()

	testLibraries(t, lib)
	config.EmbyApiKey = "test-api-key"
	vid := HashNameToID(lib.Name)

	var seenPickA, seenPickB, seenCoverPick bool
	proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/emby/DailyPicks/UserPicks":
			switch q.Get("UserId") {
			case "userA":
				seenPickA = true
				io.WriteString(w, `{"RuleId":"today001","UserId":"userA","Personalized":true,"ItemIds":["20","10"]}`)
			case "userB":
				seenPickB = true
				io.WriteString(w, `{"RuleId":"today001","UserId":"userB","Personalized":true,"ItemIds":["30"]}`)
			default:
				seenCoverPick = true
				io.WriteString(w, `{"RuleId":"today001","Personalized":false,"ItemIds":["10","20"]}`)
			}
		case r.URL.Path == "/emby/Users/userA/Items" && q.Get("Ids") == "20,10":
			// Return intentionally reversed order [10, 20] to verify rank preservation [20, 10]
			io.WriteString(w, `{"Items":[{"Id":"10","Name":"Movie 10"},{"Id":"20","Name":"Series 20"}],"TotalRecordCount":2}`)
		case r.URL.Path == "/emby/Users/userB/Items" && q.Get("Ids") == "30":
			io.WriteString(w, `{"Items":[{"Id":"30","Name":"Movie 30"}],"TotalRecordCount":1}`)
		case r.URL.Path == "/emby/Items" && q.Get("Ids") == "10,20":
			io.WriteString(w, `{"Items":[{"Id":"10","Name":"Cover 10"},{"Id":"20","Name":"Cover 20"}]}`)
		default:
			io.WriteString(w, `{"Items":[],"TotalRecordCount":0}`)
		}
	})

	// User A gets [20, 10] in exact personalized rank order
	recA := httptest.NewRecorder()
	proxy.ServeHTTP(recA, httptest.NewRequest("GET", "/emby/Users/userA/Items?ParentId="+vid, nil))
	if recA.Code != 200 {
		t.Fatalf("userA status = %d %s", recA.Code, recA.Body.String())
	}
	var respA struct {
		Items []struct{ Id string }
	}
	if err := json.Unmarshal(recA.Body.Bytes(), &respA); err != nil || len(respA.Items) != 2 || respA.Items[0].Id != "20" || respA.Items[1].Id != "10" {
		t.Fatalf("userA expected ranked [20, 10], got %s", recA.Body.String())
	}

	// User B gets strictly isolated [30]
	recB := httptest.NewRecorder()
	proxy.ServeHTTP(recB, httptest.NewRequest("GET", "/emby/Users/userB/Items?ParentId="+vid, nil))
	if recB.Code != 200 || !strings.Contains(recB.Body.String(), `"Id":"30"`) || strings.Contains(recB.Body.String(), `"Id":"20"`) {
		t.Fatalf("userB response = %d %s", recB.Code, recB.Body.String())
	}

	// Latest route returns personalized items without IsPlayed=false
	recL := httptest.NewRecorder()
	proxy.ServeHTTP(recL, httptest.NewRequest("GET", "/emby/Users/userA/Items/Latest?ParentId="+vid, nil))
	if recL.Code != 200 || !strings.Contains(recL.Body.String(), `"Id":"20"`) {
		t.Fatalf("latest response = %d %s", recL.Code, recL.Body.String())
	}

	// Cover items lookup uses public picks (empty UserId)
	coverItems, err := getCoverItems(context.Background(), lib, "test-api-key")
	if err != nil || len(coverItems) != 2 {
		t.Fatalf("getCoverItems err=%v len=%d", err, len(coverItems))
	}

	if !seenPickA || !seenPickB || !seenCoverPick {
		t.Fatalf("missing expected daily_picks calls: A=%v B=%v cover=%v", seenPickA, seenPickB, seenCoverPick)
	}
}

func TestEmby410HomeSectionsAndSectionItems(t *testing.T) {
	dailyPicksCacheMu.Lock()
	dailyPicksCache = map[string]dailyPicksCacheEntry{}
	dailyPicksCacheMu.Unlock()

	forYou := Library{
		Name:           "为你推荐",
		CollectionType: collectionMixed,
		Source:         LibrarySource{Type: sourceDailyPicks, ID: "today001"},
	}
	scifi := Library{
		Name:           "悬疑剧",
		CollectionType: collectionTVShows,
		Source:         LibrarySource{Type: sourceLibrary, ID: "1241"},
	}
	testLibraries(t, forYou, scifi)
	config.EmbyApiKey = "test-api-key"
	forYouID := HashNameToID(forYou.Name)
	scifiID := HashNameToID(scifi.Name)

	proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.EqualFold(r.URL.Path, "/emby/Users/userA/HomeSections"):
			if q.Get("mode") == "no_latest" {
				io.WriteString(w, `[{"Name":"我的媒体","Id":"smalllibrarytiles","SectionType":"userviews"},{"Name":"继续观看","Id":"resume","SectionType":"resume"}]`)
				return
			}
			if q.Get("mode") == "no_server_id" {
				io.WriteString(w, `[{"Name":"最新国产剧","Id":"latestmedia_1241","SectionType":"latestmedia","CollectionType":"tvshows","ParentId":"1241","ParentItem":{"Id":"1241","Name":"国产剧","Type":"CollectionFolder"}}]`)
				return
			}
			// Note: latestmedia_4 omits top-level CollectionType and relies on ParentItem.CollectionType fallback;
			// latestmedia_1241 includes FutureField to verify template cloning preserves future Emby fields.
			io.WriteString(w, `[
				{"Name":"我的媒体","Id":"smalllibrarytiles","SectionType":"userviews"},
				{"Name":"继续观看","Id":"resume","SectionType":"resume"},
				{"Name":"最新华语电影","Id":"latestmedia_4","SectionType":"latestmedia","ParentId":"4","ParentItem":{"Id":"4","Name":"华语电影","ServerId":"srv410","Type":"CollectionFolder","CollectionType":"movies"},"FutureField":"keepme"},
				{"Name":"最新国产剧","Id":"latestmedia_1241","SectionType":"latestmedia","CollectionType":"tvshows","ParentId":"1241","ParentItem":{"Id":"1241","Name":"国产剧","ServerId":"srv410","Type":"CollectionFolder","CollectionType":"tvshows"},"FutureField":"keepme"}
			]`)
		case strings.EqualFold(r.URL.Path, "/emby/Users/userA/Sections/smalllibrarytiles/Items") ||
			strings.EqualFold(r.URL.Path, "/emby/Users/userA/Sections/userviews/Items"):
			// Proxy must strip StartIndex/Limit for exact combined pagination.
			if q.Has("StartIndex") || q.Has("Limit") {
				t.Errorf("expected StartIndex/Limit stripped upstream for section views, got %s", r.URL.RawQuery)
			}
			io.WriteString(w, `{"Items":[
				{"Id":"4","Name":"华语电影","Type":"CollectionFolder","CollectionType":"movies","ServerId":"srv410"},
				{"Id":"1241","Name":"国产剧","Type":"CollectionFolder","CollectionType":"tvshows","ServerId":"srv410"},
				{"Id":"1242","Name":"美剧","Type":"CollectionFolder","CollectionType":"tvshows","ServerId":"srv410"},
				{"Id":"1243","Name":"日韩剧","Type":"CollectionFolder","CollectionType":"tvshows","ServerId":"srv410"}
			],"TotalRecordCount":4}`)
		case strings.EqualFold(r.URL.Path, "/emby/Users/userA/Sections/latestmedia_"+forYouID+"/Items"):
			// Upstream Emby 4.10 returns HTTP 500 for synthetic latestmedia_<virtualId>
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, "Object reference not set to an instance of an object.")
		case strings.EqualFold(r.URL.Path, "/emby/Users/userA/Sections/latestmedia_1241/Items"):
			io.WriteString(w, `{"Items":[{"Id":"900","Name":"Native Show"}],"TotalRecordCount":1}`)
		case strings.EqualFold(r.URL.Path, "/emby/Users/userA/Sections/latestmedia_999999/Items"):
			// Unknown non-virtual ID 500 must pass through untouched
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, "upstream failure")
		case r.URL.Path == "/emby/DailyPicks/UserPicks":
			io.WriteString(w, `{"RuleId":"today001","Personalized":true,"ItemIds":["50","40","30","20","10"]}`)
		case r.URL.Path == "/emby/Users/userA/Items" && q.Get("Ids") == "50,40,30,20,10":
			// Upstream must not receive StartIndex/Limit when SortBy is empty so rank ordering is preserved.
			if q.Has("StartIndex") || q.Has("Limit") {
				t.Errorf("expected StartIndex/Limit omitted for ranked daily_picks lookup, got %s", r.URL.RawQuery)
			}
			// Return scrambled order to verify rank preservation + accurate pagination slicing.
			io.WriteString(w, `{"Items":[{"Id":"10","Name":"M10"},{"Id":"20","Name":"M20"},{"Id":"30","Name":"M30"},{"Id":"40","Name":"M40"},{"Id":"50","Name":"M50"}],"TotalRecordCount":5}`)
		default:
			io.WriteString(w, `{"Items":[],"TotalRecordCount":0}`)
		}
	})

	// 1. Exact pagination on Sections/smalllibrarytiles/Items (2 virtual + 3 visible native = 5 total)
	type tilesPayload struct {
		Items            []struct{ Id, Name, ServerId string }
		TotalRecordCount int
	}
	checkTilesPage := func(path string, wantIDs []string, wantTotal int) {
		t.Helper()
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 {
			t.Fatalf("%s status = %d %s", path, rec.Code, rec.Body.String())
		}
		var payload tilesPayload
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.TotalRecordCount != wantTotal || len(payload.Items) != len(wantIDs) {
			t.Fatalf("%s got %d items total=%d, want %d items total=%d: %+v", path, len(payload.Items), payload.TotalRecordCount, len(wantIDs), wantTotal, payload)
		}
		for i, wantID := range wantIDs {
			if payload.Items[i].Id != wantID {
				t.Fatalf("%s item[%d].Id = %s, want %s", path, i, payload.Items[i].Id, wantID)
			}
		}
	}
	checkTilesPage("/emby/Users/userA/Sections/smalllibrarytiles/Items?StartIndex=0&Limit=3", []string{forYouID, scifiID, "1241"}, 5)
	checkTilesPage("/emby/Users/userA/Sections/smalllibrarytiles/Items?StartIndex=3&Limit=3", []string{"1242", "1243"}, 5)
	checkTilesPage("/emby/Users/userA/Sections/smalllibrarytiles/Items?StartIndex=10&Limit=3", []string{}, 5)
	// Overflow-safe Limit=MaxInt must not panic
	checkTilesPage("/emby/Users/userA/Sections/smalllibrarytiles/Items?StartIndex=1&Limit=9223372036854775807", []string{scifiID, "1241", "1242", "1243"}, 5)
	// Case-insensitive + userviews section ID
	checkTilesPage("/emby/users/userA/sections/userviews/items?Limit=2", []string{forYouID, scifiID}, 5)

	// 2. HomeSections injects virtual latestmedia sections, hides movies via ParentItem fallback,
	// clones template fields, and honors header language (X-Emby-Language / Accept-Language).
	reqHS := httptest.NewRequest("GET", "/emby/users/userA/homesections?displayMode=mobile,desktop", nil)
	reqHS.Header.Set("Accept-Language", "en-US,en;q=0.9")
	recHS := httptest.NewRecorder()
	proxy.ServeHTTP(recHS, reqHS)
	if recHS.Code != 200 {
		t.Fatalf("HomeSections status = %d %s", recHS.Code, recHS.Body.String())
	}
	var hs []struct {
		Id          string
		Name        string
		SectionType string
		ParentId    string
		FutureField string
		ParentItem  struct {
			Id       string
			ServerId string
		}
	}
	if err := json.Unmarshal(recHS.Body.Bytes(), &hs); err != nil {
		t.Fatal(err)
	}
	if len(hs) != 5 {
		t.Fatalf("expected 5 home sections, got %d: %s", len(hs), recHS.Body.String())
	}
	if hs[2].Id != "latestmedia_"+forYouID || hs[2].Name != "为你推荐" || hs[2].ParentItem.ServerId != "srv410" || hs[2].FutureField != "keepme" {
		t.Fatalf("unexpected virtual daily_picks section: %+v", hs[2])
	}
	if hs[3].Id != "latestmedia_"+scifiID || hs[3].Name != "Latest 悬疑剧" || hs[3].FutureField != "keepme" {
		t.Fatalf("unexpected virtual tv section (en header): %+v", hs[3])
	}
	if hs[4].Id != "latestmedia_1241" {
		t.Fatalf("expected remaining native tv latestmedia_1241, got %+v", hs[4])
	}

	// 2b. Zero native latestmedia sections passes through untouched
	recNoLatest := httptest.NewRecorder()
	proxy.ServeHTTP(recNoLatest, httptest.NewRequest("GET", "/emby/Users/userA/HomeSections?mode=no_latest", nil))
	if recNoLatest.Code != 200 || strings.Contains(recNoLatest.Body.String(), "latestmedia_") {
		t.Fatalf("expected untouched response when user disabled latestmedia, got %d %s", recNoLatest.Code, recNoLatest.Body.String())
	}

	// 2c. Missing ServerId in HomeSections does not inject empty-ServerId virtual sections
	recNoSrv := httptest.NewRecorder()
	proxy.ServeHTTP(recNoSrv, httptest.NewRequest("GET", "/emby/Users/userA/HomeSections?mode=no_server_id", nil))
	if recNoSrv.Code != 200 || strings.Contains(recNoSrv.Body.String(), forYouID) {
		t.Fatalf("expected no virtual injection when ServerId is empty, got %d %s", recNoSrv.Code, recNoSrv.Body.String())
	}

	// 3. Sections/latestmedia_<virtualId>/Items preserves DailyPicks rank across horizontal pagination
	checkSecPage := func(path string, wantIDs []string, wantTotal int) {
		t.Helper()
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 {
			t.Fatalf("%s status = %d %s", path, rec.Code, rec.Body.String())
		}
		var payload struct {
			Items            []struct{ Id string }
			TotalRecordCount int
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("%s expected object response: %v %s", path, err, rec.Body.String())
		}
		if payload.TotalRecordCount != wantTotal || len(payload.Items) != len(wantIDs) {
			t.Fatalf("%s got %d items total=%d, want %d total=%d: %+v", path, len(payload.Items), payload.TotalRecordCount, len(wantIDs), wantTotal, payload)
		}
		for i, wantID := range wantIDs {
			if payload.Items[i].Id != wantID {
				t.Fatalf("%s item[%d].Id = %s, want %s", path, i, payload.Items[i].Id, wantID)
			}
		}
	}
	checkSecPage("/emby/Users/userA/Sections/latestmedia_"+forYouID+"/Items?StartIndex=0&Limit=2", []string{"50", "40"}, 5)
	checkSecPage("/emby/users/userA/sections/latestmedia_"+forYouID+"/items?StartIndex=2&Limit=2", []string{"30", "20"}, 5)
	checkSecPage("/emby/Users/userA/Sections/latestmedia_"+forYouID+"/Items?StartIndex=4&Limit=2", []string{"10"}, 5)
	// Overflow-safe Limit=MaxInt on ranked daily_picks pagination
	checkSecPage("/emby/Users/userA/Sections/latestmedia_"+forYouID+"/Items?StartIndex=1&Limit=9223372036854775807", []string{"40", "30", "20", "10"}, 5)

	// Unicode prefix (U+0130 İ expands in UTF-8 when lowercased) must not panic in getUserId
	if got := getUserId(httptest.NewRequest("GET", "/İİ/users/userA/Sections/latestmedia_"+forYouID+"/Items", nil)); got != "userA" {
		t.Fatalf("getUserId with Unicode prefix = %q, want userA", got)
	}

	// 4. Native latestmedia_1241 passes through; unknown non-virtual 500 passes through
	recNative := httptest.NewRecorder()
	proxy.ServeHTTP(recNative, httptest.NewRequest("GET", "/emby/Users/userA/Sections/latestmedia_1241/Items?Limit=12", nil))
	if recNative.Code != 200 || !strings.Contains(recNative.Body.String(), "Native Show") {
		t.Fatalf("native latestmedia should pass through: %d %s", recNative.Code, recNative.Body.String())
	}
	recErr := httptest.NewRecorder()
	proxy.ServeHTTP(recErr, httptest.NewRequest("GET", "/emby/Users/userA/Sections/latestmedia_999999/Items?Limit=12", nil))
	if recErr.Code != 500 {
		t.Fatalf("non-virtual 500 must pass through, got %d", recErr.Code)
	}
}
