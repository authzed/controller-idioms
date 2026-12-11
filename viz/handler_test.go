package viz

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandler_Routes(t *testing.T) {
	rec := seqRecorder(t, "http")
	h := rec.Handler()

	cases := []struct {
		name       string
		path       string
		wantStatus int
		wantBody   string
	}{
		{"index", "/", http.StatusOK, "<html"},
		{"pipelines list", "/pipelines", http.StatusOK, `"http"`},
		{"xstate known", "/pipelines/http/xstate.json", http.StatusOK, `"id"`},
		{"xstate unknown", "/pipelines/nope/xstate.json", http.StatusNotFound, ""},
		{"mermaid known", "/pipelines/http/mermaid", http.StatusOK, "stateDiagram-v2"},
		{"mermaid unknown", "/pipelines/nope/mermaid", http.StatusNotFound, ""},
		{"instances known", "/pipelines/http/instances.json", http.StatusOK, "[]"},
		{"instances unknown", "/pipelines/nope/instances.json", http.StatusNotFound, ""},
		{"unmatched path", "/does-not-exist", http.StatusNotFound, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)

			require.Equal(t, tc.wantStatus, w.Code, "body: %s", w.Body.String())
			if tc.wantBody != "" {
				assert.Contains(t, w.Body.String(), tc.wantBody)
			}
		})
	}
}

func TestHandler_ContentTypes(t *testing.T) {
	rec := seqRecorder(t, "http-ct")
	h := rec.Handler()

	cases := []struct {
		path        string
		contentType string
	}{
		{"/", "text/html"},
		{"/pipelines", "application/json"},
		{"/pipelines/http-ct/xstate.json", "application/json"},
		{"/pipelines/http-ct/mermaid", "text/plain"},
		{"/pipelines/http-ct/instances.json", "application/json"},
	}

	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			assert.True(t, strings.HasPrefix(w.Header().Get("Content-Type"), tc.contentType), "got %q", w.Header().Get("Content-Type"))
		})
	}
}
