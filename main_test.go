package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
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
	libraryMap = map[string]Library{"virtual-id": {ResourceID: "real-id", ResourceType: "collection"}}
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
	libraryMap = map[string]Library{"virtual-id": {ResourceID: "real-id", ResourceType: "collection"}}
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
	lib := Library{Name: "Virtual tag", ResourceID: "tag-1", ResourceType: "tag"}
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
				"EnableImages": "false", "EnableUserData": "false", "StartIndex": "0", "Limit": "5",
				"Fields": "ProviderIds", "Filters": "IsFavorite", "SortBy": "SortName", "api_key": "test-query-key",
			} {
				if got := query.Get(k); got != want {
					t.Errorf("%s = %q, want %q", k, got, want)
				}
			}
			if query.Has("ParentId") || query.Has("parentid") {
				t.Error("virtual ParentId was forwarded to Emby")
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
	path := "/emby/Users/user/Items?parentid=" + parentID + "&tagids=other&searchterm=film&includeitemtypes=Movie" +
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
	lib := Library{Name: "Virtual", ResourceID: "real", ResourceType: "collection", CollectionType: collectionMovies}
	testLibraries(t, lib)
	id := HashNameToID(lib.Name)
	const body = `{"Items":[],"TotalRecordCount":0}`
	proxy := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("ParentId") == id {
			http.NotFound(w, r)
			return
		}
		if q.Get("ParentId") != lib.ResourceID || q.Get("IncludeItemTypes") != "Series" ||
			q.Get("StartIndex") != "0" || q.Get("Limit") != "50" {
			t.Errorf("unexpected query: %v", q)
		}
		io.WriteString(w, body)
	})
	got := httptest.NewRecorder()
	path := "/emby/Users/user/Items?ParentId=" + id + "&StartIndex=0&Limit=50&Recursive=true&IncludeItemTypes=Series"
	proxy.ServeHTTP(got, httptest.NewRequest(http.MethodGet, path, nil))
	if got.Code != http.StatusOK || got.Body.String() != body {
		t.Fatalf("response = %d %s, want %s", got.Code, got.Body, body)
	}
}

func TestVirtualBrowseDefaultsToConfiguredMediaType(t *testing.T) {
	for _, tc := range []struct {
		collectionType, query, wantFilter, wantRecursive, wantItem string
	}{
		{collectionTVShows, "", "Series", "false", "Series"},
		{collectionTVShows, "&IncludeItemTypes=Series&Recursive=true", "Series", "false", "Series"},
		{collectionMovies, "&Recursive=true", "Movie", "true", "Movie"},
		{collectionMixed, "&Recursive=true", defaultVirtualTypes, "true", "Episode"},
		{collectionTVShows, "&IncludeItemTypes=Episode&Recursive=true", "Episode", "true", "Episode"},
	} {
		t.Run(tc.collectionType+tc.query, func(t *testing.T) {
			lib := Library{Name: "Virtual", ResourceType: "collection", ResourceID: "real", CollectionType: tc.collectionType}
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
		if (len(item.Subviews) > 0) != (lib.CollectionType == collectionTVShows) {
			t.Errorf("incorrect subviews for %s: %v", lib.Name, item.Subviews)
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

func TestVirtualLookupStopsWhenRequestEnds(t *testing.T) {
	lib := Library{Name: "Virtual", ResourceID: "real", ResourceType: "collection"}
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
	lib := Library{Name: "Virtual", ResourceID: "real", ResourceType: "collection"}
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
				if q.Has("GroupItems") || q.Has("GroupItemsIntoCollections") {
					t.Error("Latest grouping was applied to the Items endpoint")
				}
				if tc.second == 401 {
					w.Header().Set("WWW-Authenticate", `Emby realm="test"`)
				}
				w.WriteHeader(tc.second)
				io.WriteString(w, tc.body)
			})
			path := "/emby/Users/user/Items/Latest?parentid=" + parentID + "&EnableUserData=false&Recursive=false&GroupItems=true"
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

func TestVirtualResourceResponseBoundary(t *testing.T) {
	imagePath := filepath.Join(t.TempDir(), "cover.png")
	image := []byte("\x89PNG\r\n\x1a\n")
	if err := os.WriteFile(imagePath, image, 0o600); err != nil {
		t.Fatal(err)
	}
	lib := Library{Name: "Virtual", Image: imagePath, ResourceID: "real", ResourceType: "collection"}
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
		{"native Latest", "GET", "/emby/Users/user/Items/Latest?ParentId=123", 200, 200},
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
