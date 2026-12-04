package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
)

func postBody(mux http.Handler, target, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

var guard = map[string]string{"X-Soulseerr": "1"}
