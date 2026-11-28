package redact_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/pitabwire/frame/v3/internal/redact"
	"github.com/stretchr/testify/require"
)

func TestURL_FollowUpLeaks(t *testing.T) {
	t.Parallel()
	cases := []struct{ raw, secret string }{
		// '@' in query or fragment must not stop sensitive-param masking
		{"https://h/cb?email=a@b.com&token=SECRET1", "SECRET1"},
		{"https://h/cb?email=a@b.com&access_token=SECRET2&x=1", "SECRET2"},
		{"https://h/u/bob@x.com/p?q=1#a@b&id_token=SECRET3", "SECRET3"},
		// additional sensitive query keys
		{"https://h/cb?code=SECRET4&state=s", "SECRET4"},
		{"https://h/x?client_assertion=SECRET8", "SECRET8"},
		{"https://h/x?aws_secret_access_key=SECRET9", "SECRET9"},
		{"https://h/x?private_key=SECRETM", "SECRETM"},
		{"https://h/x?session=SECRETN", "SECRETN"},
		// separators, encodings, case
		{"https://h/x?a=1;password=SECRET5", "SECRET5"},
		{"https://h/x?password&password=SECRETJ", "SECRETJ"},
		{"https://h/x?pass%77ord=SECRETK", "SECRETK"},
		{"https://h/x?PASSWORD=SECRETL", "SECRETL"},
		{"https://h/x?token=SECRETU#token=SECRETU2", "SECRETU2"},
		{"https://h/x?X-Amz-Signature=SECRETA", "SECRETA"},
		// keyword DSNs, including ones whose other fields contain '://'
		{"host=db password=SECRET6 options=http://x", "SECRET6"},
		{"host=db password=SECRET7 application_name=a://b", "SECRET7"},
		{"host=db password='SEC RETO' user=u", "SEC RETO"},
		{"host=db PASSWORD=SECRETP", "SECRETP"},
		{`host=db password="SECRETQ"`, "SECRETQ"},
		{"user=u password= SECRETR host=x", "SECRETR"},
		// userinfo forms (regressions)
		{"postgres://u:SECRETB@h/db?sslmode=disable", "SECRETB"},
		{"Postgres://u:SECRETC@h/db", "SECRETC"},
		{"redis://:SECRETD@h:6379/0", "SECRETD"},
		{"nats://SECRETE@h", "SECRETE"},
		{"postgres://u:SEC%zzRETF@h/db", "SEC%zzRETF"},
		{"postgres://u:SECRETG@[::1]:5432/db", "SECRETG"},
		{"postgres://u:SEC RETH@h/db", "SEC RETH"},
		{"postgres://u:SECRETI@h1,h2:5432/db", "SECRETI"},
		{"mongodb+srv://u:SECRETS@cluster/x", "SECRETS"},
		{"postgres://u:SECRETT@h/db\nother", "SECRETT"},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			t.Parallel()
			require.NotContains(t, redact.URL(tc.raw), tc.secret)
			err := redact.Error(tc.raw, fmt.Errorf("dial %q: %s: %w", tc.raw, tc.raw, errors.New("x")))
			require.NotContains(t, err.Error(), tc.secret)
		})
	}
}

func TestURL_KeepsNonSecretQueryParams(t *testing.T) {
	t.Parallel()
	got := redact.URL("https://h/cb?email=a@b.com&token=SECRET1&page=2")
	require.Contains(t, got, "page=2")
	require.NotContains(t, got, "SECRET1")
}

func TestBody_FollowUpLeaks(t *testing.T) {
	t.Parallel()
	cases := []struct{ body, secret string }{
		{`{"Authorization":"Bearer SECRET1"}`, "SECRET1"},
		{`{"cookie":"SECRETE"}`, "SECRETE"},
		{`{"session_id":"SECRETF"}`, "SECRETF"},
		{`{"sessionId":"SECRETF2"}`, "SECRETF2"},
		{`{"aws_secret_access_key":"SECRET2"}`, "SECRET2"},
		{`{"secret_key":"SECRETS"}`, "SECRETS"},
		{`{"signing_key":"SECRETT"}`, "SECRETT"},
		{`{"encryption_key":"SECRETU"}`, "SECRETU"},
		{`{"private_key":"SECRETPK"}`, "SECRETPK"},
		{`{"passphrase":"SECRET4"}`, "SECRET4"},
		{`{"passcode":"SECRET5"}`, "SECRET5"},
		{`{"otp_code":"SECRET3"}`, "SECRET3"},
		{`{"verification_code":"SECRETH"}`, "SECRETH"},
		{`{"device_code":"SECRETI"}`, "SECRETI"},
		{`{"code":"SECRET9","redirect_uri":"x"}`, "SECRET9"},
		{`grant_type=authorization_code&code=SECRETA&redirect_uri=x`, "SECRETA"},
		{`{"payload":"{\"password\":\"SECRET6\"}"}`, "SECRET6"},
		{`user[password]=SECRET7&x=1`, "SECRET7"},
		{`client%5Fsecret=SECRET8`, "SECRET8"},
		{`{"pass\u0077ord":"SECRETJ"}`, "SECRETJ"},
		{`{"password" : [ "SECRETB" , "x"]}`, "SECRETB"},
		{`{"password":{"v":"SECRETC"}}`, "SECRETC"},
		{`{"pin":1234567,"a":1}`, "1234567"},
		{`{"accessToken":"SECRETD`, "SECRETD"},
		{`{"api-key":"SECRETG"}`, "SECRETG"},
		{`{"credit_card_number":"SECRETL"}`, "SECRETL"},
		{`{"client_secret":"SEC\"RETM"}`, "RETM"},
		{`{"token":null,"password":"SECRETN"}`, "SECRETN"},
		{"{\"password\":\n\"SECRETO\"}", "SECRETO"},
		{`<password>SECRETP</password>`, "SECRETP"},
		{`{'password':'SECRETQ'}`, "SECRETQ"},
		{`{"user":{"password":"SECRETR"}}`, "SECRETR"},
		{`a=1 password=SECRETV`, "SECRETV"},
		{`a=1&Password=SECRETW`, "SECRETW"},
		{`a=1;password=SECRETY`, "SECRETY"},
		{`{"nexttoken":"x","next_page_token":"SECRETX"}`, "SECRETX"},
	}
	for _, tc := range cases {
		t.Run(tc.body, func(t *testing.T) {
			t.Parallel()
			require.NotContains(t, redact.Body(tc.body), tc.secret)
		})
	}

	require.NotPanics(t, func() { _ = redact.Body(`{"refresh_token":`) })
}

// The plain JSON "code" decision: a string value is treated as an OAuth or
// verification code and masked, while a numeric value (a status or error
// code) is kept. Benign *_code fields are kept.
func TestBody_CodeFieldDecision(t *testing.T) {
	t.Parallel()
	got := redact.Body(`{"code":404,"status_code":500,"country_code":"KE","error":"x"}`)
	for _, keep := range []string{`"code":404`, `"status_code":500`, `"country_code":"KE"`} {
		require.Contains(t, got, keep)
	}
	require.NotContains(t, redact.Body(`{"code":"abc123"}`), "abc123")
}
