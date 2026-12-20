package server

import (
	"fmt"
	"net/http"
	"net/url"
)

func parseRequestQuery(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_INPUT", fmt.Sprintf("invalid query string: %v", err))
		return nil, false
	}
	return q, true
}

func requestQuery(r *http.Request) url.Values {
	q, _ := url.ParseQuery(r.URL.RawQuery)
	return q
}

func queryOrError(r *http.Request) (url.Values, error) {
	return url.ParseQuery(r.URL.RawQuery)
}
