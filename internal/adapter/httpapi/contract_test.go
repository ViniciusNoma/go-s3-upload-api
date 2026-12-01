package httpapi_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/gorillamux"

	"github.com/ViniciusNoma/go-s3-upload-api/api"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
)

// The OpenAPI spec is the API contract. Every response produced by the
// handler tests is validated against it, so code and docs cannot drift apart.

var (
	specOnce   sync.Once
	specDoc    *openapi3.T
	specRouter routers.Router
	specErr    error
)

func loadSpec(t *testing.T) (*openapi3.T, routers.Router) {
	t.Helper()
	specOnce.Do(func() {
		loader := openapi3.NewLoader()
		specDoc, specErr = loader.LoadFromData(api.Spec)
		if specErr != nil {
			return
		}
		if specErr = specDoc.Validate(loader.Context); specErr != nil {
			return
		}
		// Match requests regardless of host (httptest uses example.com).
		specDoc.Servers = nil
		specRouter, specErr = gorillamux.NewRouter(specDoc)
	})
	if specErr != nil {
		t.Fatalf("invalid OpenAPI spec: %v", specErr)
	}
	return specDoc, specRouter
}

// assertMatchesSpec fails the test if the route is undocumented or the
// response (status, headers, JSON body) does not match the spec.
func assertMatchesSpec(t *testing.T, req *http.Request, rec *httptest.ResponseRecorder) {
	t.Helper()
	_, router := loadSpec(t)

	route, params, err := router.FindRoute(req)
	if err != nil {
		t.Fatalf("%s %s is not documented in openapi.yaml: %v", req.Method, req.URL.Path, err)
	}

	isJSON := strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json")
	input := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{
			Request:    req,
			PathParams: params,
			Route:      route,
		},
		Status: rec.Code,
		Header: rec.Header(),
		Body:   io.NopCloser(bytes.NewReader(rec.Body.Bytes())),
		Options: &openapi3filter.Options{
			IncludeResponseStatus: true,
			// Binary downloads are not decoded; status and headers are still checked.
			ExcludeResponseBody: !isJSON,
			MultiError:          true,
		},
	}
	if err := openapi3filter.ValidateResponse(context.Background(), input); err != nil {
		t.Errorf("response does not match openapi.yaml (%s %s -> %d): %v",
			req.Method, req.URL.Path, rec.Code, err)
	}
}

func TestSpec_IsValid(t *testing.T) {
	loadSpec(t)
}

// Every operation in the spec must be served by the router: a documented
// route that falls through to the mux's plain-text 404/405 fails here.
func TestSpec_EveryDocumentedOperationIsImplemented(t *testing.T) {
	doc, _ := loadSpec(t)
	h := newServer(t, memory.New())

	for path, item := range doc.Paths.Map() {
		for method := range item.Operations() {
			t.Run(method+" "+path, func(t *testing.T) {
				url := strings.ReplaceAll(path, "{key}", "missing.txt")
				rec := do(t, h, httptest.NewRequest(method, url, nil))
				if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") && rec.Code >= 400 {
					t.Fatalf("documented route is not implemented: status %d, body %q", rec.Code, rec.Body)
				}
			})
		}
	}
}

func TestDocs_ServesSpec(t *testing.T) {
	rec := doRaw(t, newServer(t, memory.New()), httptest.NewRequest(http.MethodGet, "/openapi.yaml", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/yaml" {
		t.Errorf("Content-Type = %q", ct)
	}
	if !bytes.Equal(rec.Body.Bytes(), api.Spec) {
		t.Errorf("served spec differs from the embedded one")
	}
}

func TestDocs_ServesInteractiveUI(t *testing.T) {
	rec := doRaw(t, newServer(t, memory.New()), httptest.NewRequest(http.MethodGet, "/docs", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q", ct)
	}
	if !strings.Contains(rec.Body.String(), `data-url="/openapi.yaml"`) {
		t.Errorf("docs page does not load /openapi.yaml")
	}
}
