package gitprovider

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) *http.Response

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

func reply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func TestSetBranch(t *testing.T) {
	cases := map[string]struct {
		posts     []*http.Response
		wantPatch bool
	}{
		"created":            {posts: []*http.Response{reply(201, `{}`)}},
		"commit not visible": {posts: []*http.Response{reply(422, `{"message":"Object does not exist"}`), reply(201, `{}`)}},
		"already exists":     {posts: []*http.Response{reply(422, `{"message":"Reference already exists"}`)}, wantPatch: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			posts, patched := 0, false
			g := &GitHub{Org: "o", Token: "t", Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) *http.Response {
				switch r.Method {
				case http.MethodPost:
					resp := tc.posts[posts]
					posts++
					return resp
				case http.MethodPatch:
					patched = true
					return reply(200, `{}`)
				}
				return reply(500, `{}`)
			})}}
			if err := g.setBranch(context.Background(), "o", "r", "b", "sha"); err != nil {
				t.Fatal(err)
			}
			if posts != len(tc.posts) || patched != tc.wantPatch {
				t.Fatalf("posts=%d patched=%t, want %d/%t", posts, patched, len(tc.posts), tc.wantPatch)
			}
		})
	}
}

func TestDoRawRetries5xxOnlyWhenIdempotent(t *testing.T) {
	for method, wantCalls := range map[string]int{http.MethodPatch: 2, http.MethodPost: 1} {
		calls := 0
		g := &GitHub{Client: &http.Client{Transport: roundTripFunc(func(*http.Request) *http.Response {
			calls++
			if calls == 1 {
				return reply(500, ``)
			}
			return reply(200, `{}`)
		})}}
		_, _, _ = g.doRaw(context.Background(), method, "/x", nil)
		if calls != wantCalls {
			t.Errorf("%s: calls = %d, want %d", method, calls, wantCalls)
		}
	}
}
