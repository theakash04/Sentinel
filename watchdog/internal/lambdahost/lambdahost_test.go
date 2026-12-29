package lambdahost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/events"
)

// invoke sends event the way Lambda does: as JSON in both directions.
func invoke(t *testing.T, h http.HandlerFunc, check func(context.Context) error, event string) (*events.LambdaFunctionURLResponse, error) {
	t.Helper()
	out, err := handler(h, check)(t.Context(), json.RawMessage(event))
	if err != nil || out == nil {
		return nil, err
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var resp events.LambdaFunctionURLResponse
	if err := json.Unmarshal(b, &resp); err != nil {
		t.Fatal(err)
	}
	return &resp, nil
}

// The shape is from "Request payload format" in the Lambda developer guide.
const urlEvent = `{
  "version": "2.0", "routeKey": "$default",
  "rawPath": "/hb/web%2D1", "rawQueryString": "a=1&b=x%20y",
  "headers": {"content-type": "application/json", "x-sentinel-sig": "abc", "host": "id.lambda-url.eu-west-1.on.aws"},
  "requestContext": {
    "accountId": "anonymous", "apiId": "id", "domainName": "id.lambda-url.eu-west-1.on.aws", "domainPrefix": "id",
    "http": {"method": "POST", "path": "/hb/web-1", "protocol": "HTTP/1.1", "sourceIp": "203.0.113.7", "userAgent": "sentinel"},
    "requestId": "1", "routeKey": "$default", "stage": "$default", "time": "12/Mar/2026:19:03:58 +0000", "timeEpoch": 1773342238000
  },
  "body": BODY, "isBase64Encoded": B64}`

func TestRequest(t *testing.T) {
	const body = `{"ts":1,"error":"ü <&>"}`
	for _, tc := range []struct{ body, b64 string }{
		{`"{\"ts\":1,\"error\":\"ü <&>\"}"`, "false"},
		{`"eyJ0cyI6MSwiZXJyb3IiOiLDvCA8Jj4ifQ=="`, "true"},
	} {
		h := func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			if string(b) != body || r.Method != "POST" || r.URL.Path != "/hb/web-1" || r.URL.Query().Get("b") != "x y" ||
				r.Header.Get("X-Sentinel-Sig") != "abc" || r.RemoteAddr != "203.0.113.7" || r.ContentLength != int64(len(body)) {
				t.Errorf("%s %s %q from %s, %v, %d bytes", r.Method, r.URL, b, r.RemoteAddr, r.Header, r.ContentLength)
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Add("X-Two", "a")
			w.Header().Add("X-Two", "b")
			w.WriteHeader(http.StatusConflict)
			w.WriteHeader(http.StatusOK) // only the first one counts
			_, _ = io.WriteString(w, `{"ok":`)
			_, _ = io.WriteString(w, `false}`)
		}
		event := strings.NewReplacer("BODY", tc.body, "B64", tc.b64).Replace(urlEvent)
		resp, err := invoke(t, h, nil, event)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 409 || resp.Body != `{"ok":false}` || resp.Headers["Content-Type"] != "application/json" || resp.Headers["X-Two"] != "a, b" {
			t.Errorf("%+v", resp)
		}
	}
}

func TestBadRequest(t *testing.T) {
	h := func(http.ResponseWriter, *http.Request) { t.Error("must not be called") }
	resp, err := invoke(t, h, nil, strings.NewReplacer("BODY", `"%%%"`, "B64", "true").Replace(urlEvent))
	if err != nil || resp.StatusCode != 400 {
		t.Errorf("%+v %v", resp, err)
	}
}

func TestDefaults(t *testing.T) {
	event := strings.NewReplacer("BODY", `""`, "B64", "false").Replace(urlEvent)
	resp, err := invoke(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") }, nil, event)
	// Lambda would label it application/json
	if err != nil || resp.StatusCode != 200 || resp.Headers["Content-Type"] != "text/plain; charset=utf-8" {
		t.Errorf("%+v %v", resp, err)
	}
	if resp, err = invoke(t, func(http.ResponseWriter, *http.Request) {}, nil, event); err != nil || resp.StatusCode != 200 {
		t.Errorf("a silent handler: %+v %v", resp, err)
	}
}

func TestOtherEventsRunTheCheck(t *testing.T) {
	h := func(http.ResponseWriter, *http.Request) { t.Error("not a request") }
	failure := errors.New("storage")
	for _, event := range []string{
		`{"version":"0","id":"1","detail-type":"Scheduled Event","source":"aws.events","account":"1","time":"2026-01-01T00:00:00Z","region":"eu-west-1","resources":["arn"],"detail":{}}`,
		`{}`, `"text"`, `null`, `{"version": 2}`,
	} {
		ran := 0
		resp, err := invoke(t, h, func(context.Context) error { ran++; return failure }, event)
		if resp != nil || !errors.Is(err, failure) || ran != 1 { // an error makes Lambda try again
			t.Errorf("%s: %+v %v, ran %d times", event, resp, err, ran)
		}
	}
}
