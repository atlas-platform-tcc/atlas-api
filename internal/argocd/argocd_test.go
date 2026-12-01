package argocd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAppStatus_MissingAppIsNotAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/applications/missing":
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "t", false)

	if st, err := c.AppStatus(context.Background(), "missing"); err != nil || st != (Status{}) {
		t.Fatalf("missing app: st=%+v err=%v, want empty and nil", st, err)
	}
	if _, err := c.AppStatus(context.Background(), "broken"); err == nil {
		t.Fatal("500: want an error")
	}
}
