package client

import (
	"net/http"
	"reflect"
)

// otelHTTPPkgPath is the import path of the otelhttp instrumentation package.
const otelHTTPPkgPath = "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

// isOTelHTTPTransport reports whether rt was built by otelhttp.NewTransport.
//
// Since otelhttp v0.73.0 NewTransport returns an unexported type behind
// http.RoundTripper, so the exported *otelhttp.Transport assertion Frame used to
// avoid double instrumentation no longer exists; match the concrete type's
// package instead.
func isOTelHTTPTransport(rt http.RoundTripper) bool {
	if rt == nil {
		return false
	}
	t := reflect.TypeOf(rt)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.PkgPath() == otelHTTPPkgPath
}
