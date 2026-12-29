package google

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
)

const bigQueryScope = "https://www.googleapis.com/auth/bigquery.readonly"

// GCPCost is the billing account's cost on one month's invoice after credits, before tax.
type GCPCost struct {
	Month    string  `json:"month"`
	Currency string  `json:"currency"`
	Cost     float64 `json:"cost"`
}

// GCP serves GET /costs: the billing account's cost per invoice month from the Cloud Billing export.
func (h *Handler) GCP() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/costs" {
			writeJSON(w, http.StatusNotFound, response{Status: "error", Error: "not found"})
			return
		}
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, response{Status: "error", Error: "method not allowed"})
			return
		}
		h.serve(w, "/costs", func() (any, error) { return h.gcpCosts(r.Context()) })
	})
}

func (h *Handler) gcpCosts(ctx context.Context) ([]GCPCost, error) {
	since := ""
	if h.billingSince != "" {
		since = " AND invoice.month >= '" + strings.ReplaceAll(h.billingSince, "-", "") + "'"
	}
	query := "SELECT invoice.month AS month, currency, " +
		"CAST(SUM(CAST(cost AS NUMERIC) + IFNULL((SELECT SUM(CAST(c.amount AS NUMERIC)) FROM UNNEST(credits) c), 0)) AS STRING) AS cost " +
		"FROM `" + h.billingTable + "` WHERE cost_type != 'tax'" + since + " GROUP BY month, currency ORDER BY month"
	var out struct {
		JobComplete bool   `json:"jobComplete"`
		PageToken   string `json:"pageToken"`
		Rows        []struct {
			F []struct {
				V string `json:"v"`
			} `json:"f"`
		} `json:"rows"`
	}
	tableProject, _, _ := strings.Cut(h.billingTable, ".")
	err := h.post(ctx, bigQueryScope, h.bigQueryURL+tableProject+"/queries", map[string]any{
		"query":              query,
		"useLegacySql":       false,
		"timeoutMs":          15000,
		"maximumBytesBilled": "10000000000",
	}, &out)
	if err != nil {
		return nil, fmt.Errorf("bigquery api: %w", err)
	}
	if !out.JobComplete || out.PageToken != "" {
		return nil, errors.New("bigquery api: incomplete result")
	}
	costs := []GCPCost{}
	for _, row := range out.Rows {
		if len(row.F) != 3 || len(row.F[0].V) != 6 {
			return nil, fmt.Errorf("bigquery api: unexpected row %v", row.F)
		}
		cost, err := strconv.ParseFloat(row.F[2].V, 64)
		if err != nil {
			return nil, fmt.Errorf("bigquery api: %w", err)
		}
		month := row.F[0].V
		costs = append(costs, GCPCost{Month: month[:4] + "-" + month[4:], Currency: row.F[1].V, Cost: math.Round(cost*100) / 100})
	}
	return costs, nil
}
