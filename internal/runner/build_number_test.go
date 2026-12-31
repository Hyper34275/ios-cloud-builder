package runner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMonotonicBuildNumber(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/apps":
			writeASCJSON(w, `{"data":[{"type":"apps","id":"other","attributes":{"bundleId":"com.example.app.beta"}},{"type":"apps","id":"app1","attributes":{"bundleId":"com.example.app"}}]}`)
		case r.URL.Path == "/v1/builds" && r.URL.Query().Get("cursor") == "2":
			writeASCJSON(w, `{"data":[{"type":"builds","id":"b3","attributes":{"version":"169"}}]}`)
		case r.URL.Path == "/v1/builds":
			if r.URL.Query().Get("filter[app]") != "app1" || r.URL.Query().Get("filter[preReleaseVersion.version]") != "1.0.0" {
				t.Errorf("unexpected build query: %s", r.URL.RawQuery)
			}
			writeASCJSON(w, `{"data":[{"type":"builds","id":"b1","attributes":{"version":"127.1"}},{"type":"builds","id":"b2","attributes":{"version":"1.0.0"}}],"links":{"next":"`+server.URL+`/v1/builds?cursor=2"}}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
	}))
	defer server.Close()
	client := testASCClient(t, server.Client())
	client.baseURL = server.URL
	for requested, want := range map[string]string{"133.1": "170", "169.2": "170", "170.1": "170.1", "900": "900"} {
		got, err := monotonicBuildNumber(context.Background(), client, "com.example.app", "1.0.0", requested)
		if err != nil || got != want {
			t.Errorf("monotonicBuildNumber(%s) = %q, %v; want %s", requested, got, err, want)
		}
	}
	if _, err := monotonicBuildNumber(context.Background(), client, "com.example.missing", "1.0.0", "1"); err == nil {
		t.Error("an application App Store Connect does not hold was accepted")
	}
}
