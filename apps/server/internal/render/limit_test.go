package render

import (
	"net/http"
	"testing"
	"time"
)

func TestLimiter(t *testing.T) {
	if l := newLimiter(0, 5); l != nil {
		t.Fatalf("newLimiter(0) = %v, want = nil", l)
	}
	now := time.Unix(1000, 0)
	l := newLimiter(2, 3)
	for i := range 3 {
		if ok, _ := l.allow("k", now); !ok {
			t.Fatalf("request %d refused", i)
		}
	}
	ok, wait := l.allow("k", now)
	if ok || wait != 500*time.Millisecond {
		t.Fatalf("over the burst: got = %v %v, want = false 500ms", ok, wait)
	}
	if ok, _ := l.allow("other", now); !ok {
		t.Fatal("another key shares the bucket")
	}
	if ok, _ := l.allow("k", now.Add(500*time.Millisecond)); !ok {
		t.Fatal("not refilled after 500ms")
	}
	l.allow("k", now.Add(2*time.Minute))
	if got := len(l.buckets); got != 1 {
		t.Errorf("buckets after a sweep = %d, want = 1", got)
	}
}

func TestClientIP(t *testing.T) {
	tests := []struct {
		header map[string]string
		remote string
		want   string
	}{
		{map[string]string{"X-Real-Ip": "1.1.1.1", "X-Client-Ip": "2.2.2.2"}, "3.3.3.3:5", "1.1.1.1"},
		{map[string]string{"X-Client-Ip": "2.2.2.2"}, "3.3.3.3:5", "2.2.2.2"},
		{nil, "3.3.3.3:5", "3.3.3.3"},
		{nil, "pipe", "pipe"},
	}
	for _, tc := range tests {
		r := &http.Request{Header: http.Header{}, RemoteAddr: tc.remote}
		for k, v := range tc.header {
			r.Header.Set(k, v)
		}
		if got := clientIP(r); got != tc.want {
			t.Errorf("clientIP(%v, %q) = %q, want = %q", tc.header, tc.remote, got, tc.want)
		}
	}
}
