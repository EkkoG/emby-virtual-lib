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
			// Emby 4.10 ignores StartIndex/Limit on userviews sections and always returns all user views.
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
	// 1. Sections/smalllibrarytiles/Items returns ALL combined libraries (2 virtual + 3 visible native = 5)
	// even when Emby 4.10 Web UI sends ?Limit=3 or ?Limit=16, matching Emby 4.10 native behavior.
	allFive := []string{forYouID, scifiID, "1241", "1242", "1243"}
	checkTilesPage("/emby/Users/userA/Sections/smalllibrarytiles/Items?StartIndex=0&Limit=3", allFive, 5)
	checkTilesPage("/emby/Users/userA/Sections/smalllibrarytiles/Items?Limit=16", allFive, 5)
	// Case-insensitive + userviews section ID
	checkTilesPage("/emby/users/userA/sections/userviews/items?Limit=2", allFive, 5)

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

func TestEmby410EnhancedHomeSections(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }
	intPtr := func(n int) *int { return &n }

	// 1. Validation & normalization tests
	valid := Library{
		Name:           "Spotlight",
		CollectionType: collectionMixed,
		Source:         LibrarySource{Type: sourceDailyPicks, ID: "today001"},
		HomeSection: &HomeSectionConfig{
			Title:             " 今日焦点 ",
			Subtitle:          " 每日个性化精选 ",
			ViewType:          "Spotlight",
			Position:          "TOP",
			ImageType:         "thumb",
			CardSizeOffset:    intPtr(1),
			ScrollDirection:   "horizontal",
			DisplayModes:      []string{"TV", "Desktop"},
			RefreshIntervalMs: intPtr(60000),
			SortBy:            "Random",
			SortOrder:         "ascending",
		},
	}
	if err := valid.validate(); err != nil {
		t.Fatalf("expected valid home_section, got %v", err)
	}
	if valid.HomeSection.ViewType != "spotlight" || valid.HomeSection.Position != "top" ||
		valid.HomeSection.ImageType != "Thumb" || valid.HomeSection.ScrollDirection != "Horizontal" ||
		valid.HomeSection.SortOrder != "Ascending" || valid.HomeSection.DisplayModes[0] != "tv" {
		t.Fatalf("expected normalized home_section fields, got %+v", valid.HomeSection)
	}

	invalidCases := []struct {
		name string
		hs   HomeSectionConfig
	}{
		{"hidden everywhere", HomeSectionConfig{Enabled: boolPtr(false), InViews: boolPtr(false)}},
		{"bad view_type", HomeSectionConfig{ViewType: "carousel"}},
		{"bad position", HomeSectionConfig{Position: "middle"}},
		{"bad image_type", HomeSectionConfig{ImageType: "Banner"}},
		{"offset too large", HomeSectionConfig{CardSizeOffset: intPtr(3)}},
		{"offset too small", HomeSectionConfig{CardSizeOffset: intPtr(-3)}},
		{"bad scroll", HomeSectionConfig{ScrollDirection: "Diagonal"}},
		{"bad display_mode", HomeSectionConfig{DisplayModes: []string{"fridge"}}},
		{"refresh too fast", HomeSectionConfig{RefreshIntervalMs: intPtr(500)}},
		{"bad sort_order", HomeSectionConfig{SortOrder: "Sideways"}},
	}
	for _, tc := range invalidCases {
		bad := Library{
			Name:           tc.name,
			CollectionType: collectionMixed,
			Source:         LibrarySource{Type: sourceLibrary, ID: "1"},
			HomeSection:    &tc.hs,
		}
		if err := bad.validate(); err == nil {
			t.Fatalf("expected validation error for %s", tc.name)
		}
	}

	// 2. End-to-end 4.10 enhanced HomeSections + decoupled views + RandomSeed + isEditMode
	dailyPicksCacheMu.Lock()
	dailyPicksCache = map[string]dailyPicksCacheEntry{}
	dailyPicksCacheMu.Unlock()

	spotlightLib := Library{
		Name:           "为你推荐",
		CollectionType: collectionMixed,
		Source:         LibrarySource{Type: sourceDailyPicks, ID: "today001"},
		HomeSection: &HomeSectionConfig{
			Title:             "为你推荐",
			Subtitle:          "根据你的观影口味每日精选",
			ViewType:          "spotlight",
			Position:          "top",
			RefreshIntervalMs: intPtr(1800000),
		},
	}
	homeOnlyRandom := Library{
		Name:           "随便看看",
		CollectionType: collectionMovies,
		Source:         LibrarySource{Type: sourceLibrary, ID: "4"},
		HomeSection: &HomeSectionConfig{
			InViews:         boolPtr(false),
			Title:           "手气不错",
			Subtitle:        "刷新首页换一批",
			ImageType:       "Thumb",
			CardSizeOffset:  intPtr(1),
			ScrollDirection: "Horizontal",
			Position:        "bottom",
			SortBy:          "Random",
			IsPlayed:        boolPtr(false),
		},
	}
	tvOnlyAfter := Library{
		Name:           "电视精选",
		CollectionType: collectionTVShows,
		Source:         LibrarySource{Type: sourceLibrary, ID: "1241"},
		HomeSection: &HomeSectionConfig{
			InViews:      boolPtr(false),
			Position:     "after_latest",
			DisplayModes: []string{"tv"},
		},
	}
	viewsOnly := Library{
		Name:           "仅媒体库",
		CollectionType: collectionMovies,
		Source:         LibrarySource{Type: sourceLibrary, ID: "4"},
		HomeSection: &HomeSectionConfig{
			Enabled: boolPtr(false),
		},
	}
	testLibraries(t, spotlightLib, homeOnlyRandom, tvOnlyAfter, viewsOnly)
	config.EmbyApiKey = "test-api-key"

	spotlightID := HashNameToID(spotlightLib.Name)
	randomID := HashNameToID(homeOnlyRandom.Name)
	tvID := HashNameToID(tvOnlyAfter.Name)
	viewsOnlyID := HashNameToID(viewsOnly.Name)

	// Verify generateCovers skips in_views=false libraries
	var generated []string
	generateCovers(config.Library, func(lib *Library) error {
		generated = append(generated, lib.Name)
		return nil
	})
	if len(generated) != 2 {
		t.Fatalf("expected generateCovers to run only for 2 in_views libraries, got %v", generated)
	}

	var gotRandomSortBy, gotRandomSeed, gotRandomSortOrder string
	proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/emby/Users/userA/HomeSections":
			io.WriteString(w, `[
				{"Name":"我的媒体","Id":"smalllibrarytiles","SectionType":"userviews"},
				{"Name":"继续观看","Id":"resume","SectionType":"resume"},
				{"Name":"最新国产剧","Id":"latestmedia_1241","SectionType":"latestmedia","CollectionType":"tvshows","ParentId":"1241","ParentItem":{"Id":"1241","Name":"国产剧","ServerId":"srv410","Type":"CollectionFolder","CollectionType":"tvshows"}}
			]`)
		case r.URL.Path == "/emby/Users/userA/Sections/smalllibrarytiles/Items":
			io.WriteString(w, `{"Items":[{"Id":"1241","Name":"国产剧","Type":"CollectionFolder","CollectionType":"tvshows","ServerId":"srv410"}],"TotalRecordCount":1}`)
		case r.URL.Path == "/emby/Users/userA/Sections/latestmedia_"+randomID+"/Items":
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/emby/Users/userA/Items" && q.Get("ParentId") == "4":
			gotRandomSortBy = q.Get("SortBy")
			gotRandomSeed = q.Get("RandomSeed")
			gotRandomSortOrder = q.Get("SortOrder")
			io.WriteString(w, `{"Items":[{"Id":"77","Name":"Random Movie"}],"TotalRecordCount":1}`)
		default:
			io.WriteString(w, `{"Items":[],"TotalRecordCount":0}`)
		}
	})

	// 2a. smalllibrarytiles contains ONLY in_views=true libs (为你推荐 + 仅媒体库 + 国产剧), NOT home-only libs
	recViews := httptest.NewRecorder()
	proxy.ServeHTTP(recViews, httptest.NewRequest("GET", "/emby/Users/userA/Sections/smalllibrarytiles/Items?Limit=12", nil))
	var viewsResp struct {
		Items            []struct{ Id, Name string }
		TotalRecordCount int
	}
	if err := json.Unmarshal(recViews.Body.Bytes(), &viewsResp); err != nil {
		t.Fatal(err)
	}
	if viewsResp.TotalRecordCount != 3 || len(viewsResp.Items) != 3 ||
		viewsResp.Items[0].Id != spotlightID || viewsResp.Items[1].Id != viewsOnlyID || viewsResp.Items[2].Id != "1241" {
		t.Fatalf("unexpected views items (home-only libs must be excluded): %+v", viewsResp)
	}

	// 2b. HomeSections on mobile,desktop: spotlight at index 0, tv-only excluded, views-only excluded, random at bottom without ParentItem
	recDesktop := httptest.NewRecorder()
	proxy.ServeHTTP(recDesktop, httptest.NewRequest("GET", "/emby/Users/userA/HomeSections?displayMode=mobile,desktop", nil))
	var hsDesktop []struct {
		Id              string
		Name            string
		Subtitle        string
		ViewType        string
		ImageType       string
		CardSizeOffset  int
		ScrollDirection string
		RefreshInterval int
		ParentId        string
		ParentItem      map[string]interface{}
	}
	if err := json.Unmarshal(recDesktop.Body.Bytes(), &hsDesktop); err != nil {
		t.Fatal(err)
	}
	// Expected order: [spotlight, smalllibrarytiles, resume, latestmedia_1241, random(bottom)]
	if len(hsDesktop) != 5 {
		t.Fatalf("expected 5 desktop sections, got %d: %s", len(hsDesktop), recDesktop.Body.String())
	}
	if hsDesktop[0].Id != "latestmedia_"+spotlightID || hsDesktop[0].ViewType != "spotlight" ||
		hsDesktop[0].Subtitle != "根据你的观影口味每日精选" || hsDesktop[0].RefreshInterval != 1800000 {
		t.Fatalf("unexpected top spotlight section: %+v", hsDesktop[0])
	}
	last := hsDesktop[4]
	if last.Id != "latestmedia_"+randomID || last.Name != "手气不错" || last.Subtitle != "刷新首页换一批" ||
		last.ImageType != "Thumb" || last.CardSizeOffset != 1 || last.ScrollDirection != "Horizontal" ||
		last.ParentId != "" || last.ParentItem != nil {
		t.Fatalf("unexpected home-only bottom section: %+v", last)
	}

	// 2c. HomeSections on tv: includes tv-only section right after latestmedia_1241
	recTV := httptest.NewRecorder()
	proxy.ServeHTTP(recTV, httptest.NewRequest("GET", "/emby/Users/userA/HomeSections?displayMode=tv", nil))
	var hsTV []struct{ Id string }
	if err := json.Unmarshal(recTV.Body.Bytes(), &hsTV); err != nil {
		t.Fatal(err)
	}
	if len(hsTV) != 6 || hsTV[4].Id != "latestmedia_"+tvID || hsTV[5].Id != "latestmedia_"+randomID {
		t.Fatalf("expected tv-only section after_latest on displayMode=tv, got %+v", hsTV)
	}

	// 2d. isEditMode=true / True / 1 all pass through untouched (3 original sections only)
	for _, rawEdit := range []string{"true", "True", "1"} {
		recEdit := httptest.NewRecorder()
		proxy.ServeHTTP(recEdit, httptest.NewRequest("GET", "/emby/Users/userA/HomeSections?displayMode=mobile,desktop&isEditMode="+rawEdit, nil))
		var hsEdit []struct{ Id string }
		if err := json.Unmarshal(recEdit.Body.Bytes(), &hsEdit); err != nil {
			t.Fatal(err)
		}
		if len(hsEdit) != 3 {
			t.Fatalf("isEditMode=%s must pass through untouched, got %d: %s", rawEdit, len(hsEdit), recEdit.Body.String())
		}
	}

	// 2e. RandomSeed + home_section.sort_by=Random forwarded cleanly without SortOrder=Descending,
	// and explicit client SortBy overrides home_section.sort_by.
	recRand := httptest.NewRecorder()
	proxy.ServeHTTP(recRand, httptest.NewRequest("GET", "/emby/Users/userA/Sections/latestmedia_"+randomID+"/Items?Limit=12&RandomSeed=424242", nil))
	if recRand.Code != 200 || gotRandomSortBy != "Random" || gotRandomSeed != "424242" || gotRandomSortOrder != "" {
		t.Fatalf("random section query mismatch: code=%d sortBy=%q seed=%q sortOrder=%q", recRand.Code, gotRandomSortBy, gotRandomSeed, gotRandomSortOrder)
	}
	recClientSort := httptest.NewRecorder()
	proxy.ServeHTTP(recClientSort, httptest.NewRequest("GET", "/emby/Users/userA/Sections/latestmedia_"+randomID+"/Items?Limit=12&SortBy=DateCreated", nil))
	if recClientSort.Code != 200 || gotRandomSortBy != "DateCreated" {
		t.Fatalf("client SortBy must override home_section.sort_by, got code=%d sortBy=%q", recClientSort.Code, gotRandomSortBy)
	}

	// 2f. When hasLatestSection==false (user disabled native Latest Media), top (even in_views=true) & bottom still inject gracefully
	proxyNoLatest := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `[{"Name":"我的媒体","Id":"smalllibrarytiles","SectionType":"userviews"},{"Name":"继续观看","Id":"resume","SectionType":"resume"}]`)
	})
	recNoLat := httptest.NewRecorder()
	proxyNoLatest.ServeHTTP(recNoLat, httptest.NewRequest("GET", "/emby/Users/userA/HomeSections?displayMode=mobile,desktop", nil))
	var hsNoLat []struct {
		Id         string
		ViewType   string
		ParentItem map[string]interface{}
	}
	if err := json.Unmarshal(recNoLat.Body.Bytes(), &hsNoLat); err != nil {
		t.Fatal(err)
	}
	if len(hsNoLat) != 4 || hsNoLat[0].Id != "latestmedia_"+spotlightID || hsNoLat[0].ViewType != "spotlight" ||
		hsNoLat[0].ParentItem != nil || hsNoLat[3].Id != "latestmedia_"+randomID {
		t.Fatalf("expected top & bottom sections even when hasLatestSection==false, got %+v", hsNoLat)
	}

	// 2g. daily_picks with home_section.sort_by=Random delegates shuffling/pagination to Emby (does not reorder back)
	t.Run("daily_picks with sort_by Random", func(t *testing.T) {
		dailyPicksCacheMu.Lock()
		dailyPicksCache = map[string]dailyPicksCacheEntry{}
		dailyPicksCacheMu.Unlock()

		randDaily := Library{
			Name:           "随机推荐",
			CollectionType: collectionMixed,
			Source:         LibrarySource{Type: sourceDailyPicks, ID: "today001"},
			HomeSection:    &HomeSectionConfig{SortBy: "Random"},
		}
		testLibraries(t, randDaily)
		config.EmbyApiKey = "test-api-key"
		rid := HashNameToID(randDaily.Name)

		var seenSort, seenSeed, seenLimit string
		p := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/emby/Users/userA/Sections/latestmedia_"+rid+"/Items":
				w.WriteHeader(http.StatusInternalServerError)
			case r.URL.Path == "/emby/DailyPicks/UserPicks":
				io.WriteString(w, `{"RuleId":"today001","ItemIds":["50","40","30"]}`)
			case r.URL.Path == "/emby/Users/userA/Items":
				seenSort = q.Get("SortBy")
				seenSeed = q.Get("RandomSeed")
				seenLimit = q.Get("Limit")
				// Emby returns randomly ordered [30, 50]; proxy must keep [30, 50] instead of reordering to [50, 30]
				io.WriteString(w, `{"Items":[{"Id":"30","Name":"M30"},{"Id":"50","Name":"M50"}],"TotalRecordCount":3}`)
			}
		})
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, httptest.NewRequest("GET", "/emby/Users/userA/Sections/latestmedia_"+rid+"/Items?StartIndex=0&Limit=2&RandomSeed=777", nil))
		var out struct {
			Items []struct{ Id string }
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if seenSort != "Random" || seenSeed != "777" || seenLimit != "2" || len(out.Items) != 2 || out.Items[0].Id != "30" {
			t.Fatalf("unexpected daily_picks random behavior: sort=%q seed=%q limit=%q items=%+v", seenSort, seenSeed, seenLimit, out.Items)
		}
	})

	// 2h. All in_views=false with empty Hide does not strip StartIndex/Limit on smalllibrarytiles
	t.Run("all in_views false passes smalllibrarytiles through untouched", func(t *testing.T) {
		testLibraries(t, homeOnlyRandom)
		config.Hide = nil
		var upstreamQuery string
		p := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
			upstreamQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"Items":[{"Id":"1241","Name":"国产剧","Type":"CollectionFolder","CollectionType":"tvshows","ServerId":"srv410"}],"TotalRecordCount":1}`)
		})
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, httptest.NewRequest("GET", "/emby/Users/userA/Sections/smalllibrarytiles/Items?StartIndex=0&Limit=12", nil))
		if rec.Code != 200 || !strings.Contains(upstreamQuery, "StartIndex=0") || !strings.Contains(upstreamQuery, "Limit=12") {
			t.Fatalf("expected StartIndex/Limit preserved upstream, got code=%d query=%q", rec.Code, upstreamQuery)
		}
	})

	// 2i. LoadConfig YAML round-trip normalization & unknown field rejection inside home_section
	t.Run("LoadConfig home_section YAML validation", func(t *testing.T) {
		goodPath := filepath.Join(t.TempDir(), "good.yaml")
		goodYAML := `
emby_server: http://127.0.0.1:8096
library:
  - name: 焦点推荐
    collection_type: mixed
    source: {type: daily_picks, id: "today001"}
    home_section:
      view_type: Spotlight
      position: TOP
      image_type: thumb
      scroll_direction: vertical
      display_modes: [TV, Desktop]
      sort_order: ascending
`
		if err := os.WriteFile(goodPath, []byte(goodYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(goodPath)
		if err != nil {
			t.Fatalf("LoadConfig good YAML failed: %v", err)
		}
		hs := cfg.Library[0].HomeSection
		if hs == nil || hs.ViewType != "spotlight" || hs.Position != "top" || hs.ImageType != "Thumb" || hs.ScrollDirection != "Vertical" || hs.SortOrder != "Ascending" {
			t.Fatalf("LoadConfig did not persist normalized home_section: %+v", hs)
		}

		badPath := filepath.Join(t.TempDir(), "bad.yaml")
		badYAML := `
emby_server: http://127.0.0.1:8096
library:
  - name: 坏配置
    collection_type: mixed
    source: {type: daily_picks, id: "today001"}
    home_section:
      unknown_option: true
`
		if err := os.WriteFile(badPath, []byte(badYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(badPath); err == nil {
			t.Fatal("expected LoadConfig to reject unknown field inside home_section")
		}
	})
}

func TestMobileSpotlightPortraitPosterAdaptation(t *testing.T) {
	t.Run("config validation", func(t *testing.T) {
		goodPath := filepath.Join(t.TempDir(), "good_mobile.yaml")
		goodYAML := `
emby_server: http://127.0.0.1:8096
library:
  - name: 为你推荐
    collection_type: mixed
    source: {type: daily_picks, id: "today001"}
    home_section:
      view_type: spotlight
      position: top
      mobile_spotlight_image: primary
`
		if err := os.WriteFile(goodPath, []byte(goodYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(goodPath)
		if err != nil {
			t.Fatalf("LoadConfig failed: %v", err)
		}
		if cfg.Library[0].HomeSection.MobileSpotlightImage != "Primary" {
			t.Fatalf("expected Primary, got %q", cfg.Library[0].HomeSection.MobileSpotlightImage)
		}

		// Reject mobile_spotlight_image when view_type != spotlight
		badNonSpotlight := filepath.Join(t.TempDir(), "bad_non_spotlight.yaml")
		if err := os.WriteFile(badNonSpotlight, []byte(`
emby_server: http://127.0.0.1:8096
library:
  - name: 普通卡片
    collection_type: mixed
    source: {type: daily_picks, id: "today001"}
    home_section:
      view_type: cards
      mobile_spotlight_image: Primary
`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(badNonSpotlight); err == nil {
			t.Fatal("expected error when mobile_spotlight_image used with non-spotlight view_type")
		}

		// Reject unsupported value
		badVal := filepath.Join(t.TempDir(), "bad_val.yaml")
		if err := os.WriteFile(badVal, []byte(`
emby_server: http://127.0.0.1:8096
library:
  - name: 坏值
    collection_type: mixed
    source: {type: daily_picks, id: "today001"}
    home_section:
      view_type: spotlight
      mobile_spotlight_image: Banner
`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(badVal); err == nil {
			t.Fatal("expected error for invalid mobile_spotlight_image value")
		}
	})

	t.Run("isMobilePortraitRequest classification", func(t *testing.T) {
		cases := []struct {
			name     string
			url      string
			ua       string
			auth     string
			stdAuth  string
			client   string
			device   string
			secChMob string
			want     bool
		}{
			{"iphone safari", "/emby/Users/u/HomeSections?displayMode=mobile,desktop", "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148 Safari/604.1", "", "", "", "", "", true},
			{"android mobile chrome", "/emby/Users/u/HomeSections?displayMode=mobile,desktop", "Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 Chrome/130.0.0.0 Mobile Safari/537.36", "", "", "", "", "", true},
			{"emby for ios iphone", "/emby/Users/u/HomeSections?displayMode=mobile,desktop", "Emby/2.2.30", `Emby Client="Emby for iOS", Device="iPhone 16 Pro", DeviceId="abc"`, "", "", "", "", true},
			{"url-encoded MediaBrowser auth iphone", "/emby/Users/u/HomeSections?displayMode=mobile,desktop", "Emby/2.2.30", "", `MediaBrowser Client="Emby%20for%20iOS", Device="My%20Phone"`, "", "", "", true},
			{"unicode dotted I before Client does not panic", "/emby/Users/u/HomeSections?displayMode=mobile,desktop", "Emby/2.2.30", `MediaBrowser Device="İstanbul Phone", Client="Emby for iOS"`, "", "", "", "", true},
			{"emby for android phone", "/emby/Users/u/HomeSections?displayMode=mobile,desktop", "Dalvik/2.1.0", "", "", "Emby for Android", "Xiaomi 15", "", true},
			{"explicit mobile displayMode", "/emby/Users/u/HomeSections?displayMode=mobile", "CustomClient/1.0", "", "", "", "", "", true},
			{"sec-ch-ua-mobile reduced UA", "/emby/Users/u/HomeSections?displayMode=mobile,desktop", "Mozilla/5.0 (Linux; Android 10; K) Chrome/130.0.0.0 Safari/537.36", "", "", "", "", "?1", true},
			{"macbook desktop", "/emby/Users/u/HomeSections?displayMode=mobile,desktop", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/131.0.0.0 Safari/537.36", "", "", "Emby Web", "Chrome macOS", "", false},
			{"ipad safari", "/emby/Users/u/HomeSections?displayMode=mobile,desktop", "Mozilla/5.0 (iPad; CPU OS 18_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148 Safari/604.1", "", "", "", "", "", false},
			{"ipad with explicit displayMode=mobile stays landscape", "/emby/Users/u/HomeSections?displayMode=mobile", "Emby/2.2.59", `Emby Client="Emby for iOS", Device="iPad"`, "", "", "", "", false},
			{"android tablet sm-x excluded", "/emby/Users/u/HomeSections?displayMode=mobile", "Dalvik/2.1.0", "", "", "Emby for Android", "SM-X710", "", false},
			{"huawei matepad excluded", "/emby/Users/u/HomeSections?displayMode=mobile,desktop", "Dalvik/2.1.0", "", "", "Emby for Android", "MatePad Pro", "", false},
			{"url-encoded Apple TV excluded", "/emby/Users/u/HomeSections?displayMode=mobile,desktop", "Emby/2.2", "", `MediaBrowser Client="Emby%20for%20iOS", Device="Apple%20TV"`, "", "", "", false},
			{"android tv displayMode=tv", "/emby/Users/u/HomeSections?displayMode=tv", "Dalvik/2.1.0", "", "", "Emby for Android", "HN55DNTA", "", false},
			{"apple tv displayMode=tv", "/emby/Users/u/HomeSections?displayMode=tv", "Emby/2.2", `Emby Client="Emby for iOS", Device="Apple TV"`, "", "", "", "", false},
		}
		for _, tc := range cases {
			req := httptest.NewRequest("GET", tc.url, nil)
			if tc.ua != "" {
				req.Header.Set("User-Agent", tc.ua)
			}
			if tc.auth != "" {
				req.Header.Set("X-Emby-Authorization", tc.auth)
			}
			if tc.stdAuth != "" {
				req.Header.Set("Authorization", tc.stdAuth)
			}
			if tc.client != "" {
				req.Header.Set("X-Emby-Client", tc.client)
			}
			if tc.device != "" {
				req.Header.Set("X-Emby-Device-Name", tc.device)
			}
			if tc.secChMob != "" {
				req.Header.Set("Sec-CH-UA-Mobile", tc.secChMob)
			}
			if got := isMobilePortraitRequest(req); got != tc.want {
				t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("end-to-end HomeSections and section items rewrite", func(t *testing.T) {
		dailyPicksCacheMu.Lock()
		dailyPicksCache = map[string]dailyPicksCacheEntry{}
		dailyPicksCacheMu.Unlock()

		spotLib := Library{
			Name:           "为你推荐",
			CollectionType: collectionMixed,
			Source:         LibrarySource{Type: sourceDailyPicks, ID: "today001"},
			HomeSection: &HomeSectionConfig{
				Title:                "为你推荐",
				ViewType:             "spotlight",
				Position:             homePosTop,
				MobileSpotlightImage: "Primary",
			},
		}
		testLibraries(t, spotLib)
		config.EmbyApiKey = "test-api-key"
		spotID := HashNameToID(spotLib.Name)

		itemsJSON := `{
			"Items": [
				{
					"Id": "101",
					"Name": "罗马假日",
					"Type": "Movie",
					"PrimaryImageAspectRatio": 0.6667,
					"ImageTags": {"Primary": "p101", "Logo": "l101", "Thumb": "t101"},
					"BackdropImageTags": ["b101"]
				},
				{
					"Id": "102",
					"Name": "无竖版海报影片",
					"Type": "Movie",
					"ImageTags": {"Thumb": "t102"},
					"BackdropImageTags": ["b102"]
				},
				{
					"Id": "103",
					"Name": "横图主图条目",
					"Type": "Video",
					"PrimaryImageAspectRatio": 1.7778,
					"ImageTags": {"Primary": "p103", "Thumb": "t103"},
					"BackdropImageTags": ["b103"]
				},
				{
					"Id": "104",
					"Name": "第1集",
					"Type": "Episode",
					"SeriesPrimaryImageTag": "sp104",
					"ParentBackdropImageTags": ["pb104"],
					"ParentBackdropItemId": "s104",
					"ParentThumbImageTag": "pt104",
					"ParentThumbItemId": "s104"
				}
			],
			"TotalRecordCount": 4
		}`

		var seenEnableImgTypes, seenFields string
		p := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/emby/Users/userA/HomeSections":
				io.WriteString(w, `[{"Id":"smalllibrarytiles","Name":"我的媒体","SectionType":"userviews","ServerId":"srv410"}]`)
			case r.URL.Path == "/emby/Users/userA/Sections/latestmedia_"+spotID+"_mobile/Items":
				// Simulate Emby 4.10 returning HTTP 400 on non-numeric synthetic section ID
				w.WriteHeader(http.StatusBadRequest)
			case r.URL.Path == "/emby/Users/userA/Sections/latestmedia_"+spotID+"/Items":
				w.WriteHeader(http.StatusInternalServerError)
			case r.URL.Path == "/emby/DailyPicks/UserPicks":
				io.WriteString(w, `{"RuleId":"today001","ItemIds":["101","102","103","104"]}`)
			case r.URL.Path == "/emby/Users/userA/Items":
				seenEnableImgTypes = r.URL.Query().Get("EnableImageTypes")
				seenFields = r.URL.Query().Get("Fields")
				io.WriteString(w, itemsJSON)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		// 1. Mobile HomeSections receives _mobile section ID
		reqHS := httptest.NewRequest("GET", "/emby/Users/userA/HomeSections?displayMode=mobile,desktop", nil)
		reqHS.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) Mobile/15E148 Safari/604.1")
		recHS := httptest.NewRecorder()
		p.ServeHTTP(recHS, reqHS)
		var sections []struct{ Id string }
		if err := json.Unmarshal(recHS.Body.Bytes(), &sections); err != nil {
			t.Fatal(err)
		}
		if len(sections) < 1 || sections[0].Id != "latestmedia_"+spotID+"_mobile" {
			t.Fatalf("expected _mobile spotlight section id on iPhone, got %+v", sections)
		}

		// 2. Android TV (unified Emby for Android, displayMode=tv) gets standard section ID,
		//    and subsequent /Sections/latestmedia_<id>/Items (without displayMode) MUST NOT strip backdrops.
		reqTVHS := httptest.NewRequest("GET", "/emby/Users/userA/HomeSections?displayMode=tv", nil)
		reqTVHS.Header.Set("X-Emby-Client", "Emby for Android")
		reqTVHS.Header.Set("X-Emby-Device-Name", "HN55DNTA")
		recTVHS := httptest.NewRecorder()
		p.ServeHTTP(recTVHS, reqTVHS)
		var tvSections []struct{ Id string }
		if err := json.Unmarshal(recTVHS.Body.Bytes(), &tvSections); err != nil {
			t.Fatal(err)
		}
		if len(tvSections) < 1 || tvSections[0].Id != "latestmedia_"+spotID {
			t.Fatalf("expected standard spotlight section id on TV, got %+v", tvSections)
		}
		reqTVItems := httptest.NewRequest("GET", "/emby/Users/userA/Sections/latestmedia_"+spotID+"/Items?Limit=8", nil)
		reqTVItems.Header.Set("X-Emby-Client", "Emby for Android")
		reqTVItems.Header.Set("X-Emby-Device-Name", "HN55DNTA")
		recTVItems := httptest.NewRecorder()
		p.ServeHTTP(recTVItems, reqTVItems)
		var tvOut struct {
			Items []struct {
				Id                string
				ImageTags         map[string]string
				BackdropImageTags []string
			}
		}
		if err := json.Unmarshal(recTVItems.Body.Bytes(), &tvOut); err != nil {
			t.Fatal(err)
		}
		if tvOut.Items[0].ImageTags["Thumb"] != "t101" || len(tvOut.Items[0].BackdropImageTags) != 1 {
			t.Fatalf("TV spotlight items must keep Backdrop & Thumb untouched: %+v", tvOut.Items[0])
		}

		// 3. Mobile _mobile section items (even when upstream returns 400 and client omitted Primary/PrimaryImageAspectRatio):
		//    ensures Primary & PrimaryImageAspectRatio requested upstream, strips Backdrop/Thumb on 101 & 104,
		//    and preserves fallback Backdrop/Thumb on 102 & 103.
		recMob := httptest.NewRecorder()
		p.ServeHTTP(recMob, httptest.NewRequest("GET", "/emby/Users/userA/Sections/latestmedia_"+spotID+"_mobile/Items?Limit=8&EnableImageTypes=Backdrop,Thumb,Logo&Fields=Genres", nil))
		if recMob.Code != 200 {
			t.Fatalf("expected HTTP 200 on mobile section items (upstream 400), got %d", recMob.Code)
		}
		if !strings.Contains(seenEnableImgTypes, "Primary") || !strings.Contains(seenFields, "PrimaryImageAspectRatio") {
			t.Fatalf("expected upstream query to ensure Primary and PrimaryImageAspectRatio, got EnableImageTypes=%q Fields=%q", seenEnableImgTypes, seenFields)
		}
		var mobOut struct {
			Items []struct {
				Id                      string
				ImageTags               map[string]string
				BackdropImageTags       []string
				ParentBackdropImageTags []string
				ParentThumbImageTag     string
				SeriesPrimaryImageTag   string
			}
		}
		if err := json.Unmarshal(recMob.Body.Bytes(), &mobOut); err != nil {
			t.Fatal(err)
		}
		if len(mobOut.Items) != 4 {
			t.Fatalf("expected 4 items, got %d", len(mobOut.Items))
		}
		if mobOut.Items[0].ImageTags["Primary"] != "p101" || mobOut.Items[0].ImageTags["Logo"] != "l101" ||
			mobOut.Items[0].ImageTags["Thumb"] != "" || len(mobOut.Items[0].BackdropImageTags) != 0 {
			t.Fatalf("item 101 not rewritten for mobile portrait spotlight: %+v", mobOut.Items[0])
		}
		if mobOut.Items[1].ImageTags["Thumb"] != "t102" || len(mobOut.Items[1].BackdropImageTags) != 1 {
			t.Fatalf("item 102 without Primary should keep fallback Backdrop/Thumb: %+v", mobOut.Items[1])
		}
		if mobOut.Items[2].ImageTags["Thumb"] != "t103" || len(mobOut.Items[2].BackdropImageTags) != 1 {
			t.Fatalf("item 103 with landscape Primary should keep Backdrop/Thumb: %+v", mobOut.Items[2])
		}
		if mobOut.Items[3].SeriesPrimaryImageTag != "sp104" || len(mobOut.Items[3].ParentBackdropImageTags) != 0 || mobOut.Items[3].ParentThumbImageTag != "" {
			t.Fatalf("episode 104 with SeriesPrimaryImageTag should strip parent backdrop/thumb: %+v", mobOut.Items[3])
		}
	})
}
