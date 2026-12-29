// Package lambdahost runs the watchdog on AWS Lambda. Requests to the function's
// URL go to the same HTTP handler as on every other host. Any other event, such
// as the one from the schedule, runs the checks.
package lambdahost

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"strings"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
)

// Detected reports whether Lambda started this process.
func Detected() bool { return os.Getenv("AWS_LAMBDA_RUNTIME_API") != "" }

// Run handles events until Lambda ends the process.
func Run(h http.Handler, check func(context.Context) error) {
	lambda.Start(handler(h, check))
}

func handler(h http.Handler, check func(context.Context) error) func(context.Context, json.RawMessage) (any, error) {
	return func(ctx context.Context, event json.RawMessage) (any, error) {
		// API Gateway's HTTP APIs send the same format as function URLs.
		var req events.LambdaFunctionURLRequest
		if err := json.Unmarshal(event, &req); err != nil || req.RequestContext.HTTP.Method == "" {
			return nil, check(ctx)
		}
		return serve(ctx, h, &req), nil
	}
}

func serve(ctx context.Context, h http.Handler, req *events.LambdaFunctionURLRequest) *events.LambdaFunctionURLResponse {
	w := &response{header: http.Header{}}
	r, err := request(ctx, req)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
	} else {
		h.ServeHTTP(w, r)
	}
	w.WriteHeader(http.StatusOK) // if the handler wrote nothing
	if w.header.Get("Content-Type") == "" {
		w.header.Set("Content-Type", http.DetectContentType(w.body.Bytes()))
	}
	out := &events.LambdaFunctionURLResponse{StatusCode: w.code, Headers: map[string]string{}, Body: w.body.String()}
	for k, v := range w.header {
		out.Headers[k] = strings.Join(v, ", ")
	}
	return out
}

func request(ctx context.Context, req *events.LambdaFunctionURLRequest) (*http.Request, error) {
	body := []byte(req.Body)
	if req.IsBase64Encoded {
		var err error
		if body, err = base64.StdEncoding.DecodeString(req.Body); err != nil {
			return nil, err
		}
	}
	url := "https://" + req.RequestContext.DomainName + req.RawPath
	if req.RawQueryString != "" {
		url += "?" + req.RawQueryString
	}
	r, err := http.NewRequestWithContext(ctx, req.RequestContext.HTTP.Method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range req.Headers {
		r.Header.Set(k, v)
	}
	r.RemoteAddr = req.RequestContext.HTTP.SourceIP
	return r, nil
}

// response collects what a handler writes.
type response struct {
	code   int
	header http.Header
	body   bytes.Buffer
}

func (w *response) Header() http.Header { return w.header }

func (w *response) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}

func (w *response) Write(b []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(b)
}
