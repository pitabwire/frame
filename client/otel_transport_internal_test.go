package client

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

func TestIsOTelHTTPTransport(t *testing.T) {
	cases := []struct {
		name string
		rt   http.RoundTripper
		want bool
	}{
		{"nil", nil, false},
		{"default transport", http.DefaultTransport, false},
		{"frame redacting transport", spanURLRedactingTransport{inner: http.DefaultTransport}, false},
		{"otelhttp transport", otelhttp.NewTransport(http.DefaultTransport), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isOTelHTTPTransport(tc.rt))
		})
	}
}
