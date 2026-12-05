package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
)

func TestCoverGenerationUpstreamFailures(t *testing.T) {
	lib := Library{Name: "cover-test-" + t.Name(), Source: LibrarySource{Type: sourceLibrary, ID: "lib-1", Filter: &SourceFilter{Type: "studio", ID: "studio-1"}}}
	testLibraries(t, lib)
	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
	if err != nil {
		t.Fatal(err)
	}
	oldDB := badgerDB
	badgerDB = db
	t.Cleanup(func() {
		badgerDB = oldDB
		db.Close()
	})

	for _, tc := range []struct {
		name, body, wantError string
		status                int
	}{
		{"denied list", `{"Items":[]}`, "HTTP 401", http.StatusUnauthorized},
		{"unavailable list", "", "HTTP 503", http.StatusServiceUnavailable},
		{"malformed JSON", "not-json", "fetch cover items", http.StatusOK},
		{"missing items", "{}", "invalid cover item list", http.StatusOK},
		{"null items", `{"Items":null}`, "invalid cover item list", http.StatusOK},
		{"invalid item", `{"Items":[null]}`, "invalid item in cover list", http.StatusOK},
		{"no items", `{"Items":[]}`, "", http.StatusOK},
		{"no image tags", `{"Items":[{"Id":"1"}]}`, "", http.StatusOK},
		{"failed image download", `{"Items":[{"Id":"1","ImageTags":{"Primary":"image"}}]}`, "HTTP 404", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const apiKey = "cover-test-key"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/emby/Items":
					query := r.URL.Query()
					if got := query.Get("API_KEY"); got != apiKey {
						t.Error("cover fetch did not use the configured API key")
					}
					if query.Get("ParentId") != "lib-1" || query.Get("StudioIds") != "studio-1" ||
						query.Get("Recursive") != "true" || query.Get("GroupItemsIntoCollections") != "false" {
						t.Error("cover fetch did not use the configured source")
					}
					if query.Get("Limit") != strconv.Itoa(coverCandidateLimit) || query.Get("EnableTotalRecordCount") != "false" ||
						query.Get("EnableUserData") != "false" || query.Get("EnableImageTypes") != "Primary" {
						t.Error("cover fetch did not limit candidates and fields")
					}
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.body)
				case "/emby/Items/1/Images/Primary":
					http.Error(w, "missing image", http.StatusNotFound)
				default:
					t.Error("unexpected upstream request")
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			config.EmbyServer, config.EmbyApiKey = server.URL, apiKey
			err := getImage(&lib)
			if tc.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("expected an error containing %q, got %v", tc.wantError, err)
			}
			if strings.Contains(err.Error(), apiKey) {
				t.Fatal("cover error exposes the configured key")
			}
		})
	}
}

func TestCoverStartupLimitsConcurrentJobs(t *testing.T) {
	var active, processed atomic.Int32
	started := make(chan struct{}, 5)
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		generateCovers(make([]Library, cap(started)), func(*Library) error {
			if n := active.Add(1); n > coverWorkers {
				t.Errorf("active cover jobs = %d, limit = %d", n, coverWorkers)
			}
			started <- struct{}{}
			<-release
			active.Add(-1)
			processed.Add(1)
			return nil
		})
	}()
	t.Cleanup(func() {
		close(release)
		<-done
		if n := processed.Load(); n != int32(cap(started)) {
			t.Errorf("processed %d cover jobs, want %d", n, cap(started))
		}
	})
	for range coverWorkers {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("cover workers did not start")
		}
	}
	if n := active.Load(); n != coverWorkers {
		t.Errorf("active cover jobs = %d, want %d", n, coverWorkers)
	}
}
