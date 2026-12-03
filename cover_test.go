package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v4"
)

func TestCoverGenerationUpstreamFailures(t *testing.T) {
	lib := Library{Name: "cover-test-" + t.Name(), ResourceType: "collection", ResourceID: "1"}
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
					if got := r.URL.Query().Get("API_KEY"); got != apiKey {
						t.Error("cover fetch did not use the configured API key")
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
