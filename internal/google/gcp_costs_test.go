package google

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGCPCosts(t *testing.T) {
	h, f := newTestHandler(t, "", "")
	h.bigQueryURL = strings.TrimSuffix(h.gaURL, "/ga/") + "/bq/"
	h.billingTable = "billing-home.costs.export_v1"
	get := func(path string) (int, string) {
		w := httptest.NewRecorder()
		h.GCP().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code, strings.TrimSpace(w.Body.String())
	}

	f.bodies["/bq/billing-home/queries"] = `{"jobComplete":true,"rows":[{"f":[{"v":"202611"},{"v":"KRW"},{"v":"123456.785"}]},{"f":[{"v":"202612"},{"v":"KRW"},{"v":"10"}]}]}`
	want := `{"status":"ok","result":[{"month":"2026-11","currency":"KRW","cost":123456.79},{"month":"2026-12","currency":"KRW","cost":10}]}`
	if code, body := get("/costs"); code != http.StatusOK || body != want {
		t.Errorf("%d %s", code, body)
	}
	query, _ := f.lastBody["query"].(string)
	if !strings.Contains(query, "FROM `billing-home.costs.export_v1`") {
		t.Errorf("query=%s", query)
	}
	if strings.Contains(query, "invoice.month >=") {
		t.Errorf("unexpected month filter: %s", query)
	}
	h.billingSince = "2026-12"
	get("/costs")
	if query, _ := f.lastBody["query"].(string); !strings.Contains(query, "WHERE cost_type != 'tax' AND invoice.month >= '202612' GROUP BY") {
		t.Errorf("query=%s", query)
	}

	for name, body := range map[string]string{
		"incomplete": `{"jobComplete":false}`,
		"more pages": `{"jobComplete":true,"pageToken":"x"}`,
		"bad cost":   `{"jobComplete":true,"rows":[{"f":[{"v":"202611"},{"v":"KRW"},{"v":"x"}]}]}`,
		"null month": `{"jobComplete":true,"rows":[{"f":[{"v":null},{"v":"KRW"},{"v":"1"}]}]}`,
	} {
		f.bodies["/bq/billing-home/queries"] = body
		if code, got := get("/costs"); code != http.StatusBadGateway {
			t.Errorf("%s: %d %s", name, code, got)
		}
	}
	if code, _ := get("/other"); code != http.StatusNotFound {
		t.Errorf("unknown path: %d", code)
	}
}
