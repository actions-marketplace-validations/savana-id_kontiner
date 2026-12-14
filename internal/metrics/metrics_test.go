package metrics

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func scrape(t *testing.T, gauges []Gauge, err error) (int, string) {
	t.Helper()
	h := Handler(func(context.Context) ([]Gauge, error) { return gauges, err })
	res := httptest.NewRecorder()
	h.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return res.Code, res.Body.String()
}

func TestHandlerFormatsTypesAndValues(t *testing.T) {
	code, body := scrape(t, []Gauge{
		{Name: "a_total", Help: "A.", Type: "counter", Samples: []Sample{{Value: 2.5}}},
		{Name: "b", Help: "B.", Samples: []Sample{
			{Labels: map[string]string{"z": "1", "a": "q\"\n\\"}, Value: 1_700_000_000},
			{Value: 0.001},
		}},
	}, nil)
	if code != http.StatusOK {
		t.Fatal(code)
	}
	for _, want := range []string{
		"# TYPE a_total counter\na_total 2.5\n",
		"# TYPE b gauge\n",
		`b{a="q\"\n\\",z="1"} 1700000000`,
		"b 0.001\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
}

func TestHandlerIntegersStayExact(t *testing.T) {
	_, body := scrape(t, []Gauge{{Name: "n", Samples: []Sample{{Value: 42}, {Value: 1048576}}}}, nil)
	if !strings.Contains(body, "n 42\n") || !strings.Contains(body, "n 1048576\n") {
		t.Errorf("body:\n%s", body)
	}
}

func TestHandlerFailsWholeScrape(t *testing.T) {
	code, body := scrape(t, []Gauge{{Name: "x"}}, errors.New("boom"))
	if code != http.StatusServiceUnavailable || strings.Contains(body, "boom") {
		t.Errorf("%d %q", code, body)
	}
}
