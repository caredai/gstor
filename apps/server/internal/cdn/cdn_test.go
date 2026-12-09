package cdn_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/caredai/gstor/apps/server/internal/cdn"
)

func TestPurge(t *testing.T) {
	var got []map[string]any
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/base/purge" || r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("request %s %s auth %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		got = append(got, m)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	p, err := cdn.New(srv.URL+"/base/?x=1", "k", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, c := range []struct{ bucket, name, want string }{
		{"b", "a/x.png", "object"}, {"b", "", "bucket"}, {"", "", "tenant"},
	} {
		if err := p.Purge(ctx, "t1", c.bucket, c.name); err != nil {
			t.Fatal(err)
		}
		last := got[len(got)-1]
		if last["type"] != c.want || last["tenant"].(map[string]any)["ref"] != "t1" {
			t.Errorf("body = %v, want type %s", last, c.want)
		}
	}
	if got[0]["objectName"] != "a/x.png" || got[0]["bucketId"] != "b" {
		t.Errorf("object body = %v", got[0])
	}
	status = http.StatusBadGateway
	if err := p.Purge(ctx, "t1", "", ""); err == nil {
		t.Error("Purge() with a 502 = nil, want an error")
	}
	if _, err := cdn.New("not a url", "", nil); err == nil {
		t.Error("New(invalid) = nil error")
	}
}
