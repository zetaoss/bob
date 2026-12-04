package google

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
)

// GSCSitemap is one sitemap Search Console knows for the site. Children of a sitemap index are
// listed after it with Parent set. Submitted is the URL count Search Console read from it; Search
// Console no longer reports how many of them are indexed.
type GSCSitemap struct {
	Path           string `json:"path"`
	Parent         string `json:"parent,omitempty"`
	IsIndex        bool   `json:"is_index"`
	IsPending      bool   `json:"is_pending"`
	LastSubmitted  string `json:"last_submitted,omitempty"`
	LastDownloaded string `json:"last_downloaded,omitempty"`
	Errors         int64  `json:"errors"`
	Warnings       int64  `json:"warnings"`
	Submitted      int64  `json:"submitted"`
}

// GSCInspection is the index status Search Console reports for one URL.
type GSCInspection struct {
	URL             string `json:"url"`
	Verdict         string `json:"verdict"`
	CoverageState   string `json:"coverage_state"`
	IndexingState   string `json:"indexing_state"`
	RobotsTxtState  string `json:"robots_txt_state"`
	PageFetchState  string `json:"page_fetch_state"`
	LastCrawlTime   string `json:"last_crawl_time,omitempty"`
	GoogleCanonical string `json:"google_canonical,omitempty"`
	UserCanonical   string `json:"user_canonical,omitempty"`
	CrawledAs       string `json:"crawled_as,omitempty"`
}

type sitemapList struct {
	Sitemap []struct {
		Path            string `json:"path"`
		LastSubmitted   string `json:"lastSubmitted"`
		LastDownloaded  string `json:"lastDownloaded"`
		IsPending       bool   `json:"isPending"`
		IsSitemapsIndex bool   `json:"isSitemapsIndex"`
		Errors          string `json:"errors"`
		Warnings        string `json:"warnings"`
		Contents        []struct {
			Submitted string `json:"submitted"`
		} `json:"contents"`
	} `json:"sitemap"`
}

// gscSitemaps lists the site's submitted sitemaps and, one level down, the children of each index.
func (h *Handler) gscSitemaps(ctx context.Context) ([]GSCSitemap, error) {
	base := h.gscURL + url.PathEscape(h.siteURL) + "/sitemaps"
	top, err := h.listSitemaps(ctx, base, "")
	if err != nil {
		return nil, err
	}
	out := []GSCSitemap{}
	for _, s := range top {
		out = append(out, s)
		if !s.IsIndex {
			continue
		}
		children, err := h.listSitemaps(ctx, base+"?sitemapIndex="+url.QueryEscape(s.Path), s.Path)
		if err != nil {
			return nil, err
		}
		out = append(out, children...)
	}
	return out, nil
}

func (h *Handler) listSitemaps(ctx context.Context, endpoint, parent string) ([]GSCSitemap, error) {
	var payload sitemapList
	if err := h.get(ctx, gscScope, endpoint, &payload); err != nil {
		return nil, fmt.Errorf("gsc sitemaps api: %w", err)
	}
	out := []GSCSitemap{}
	for _, s := range payload.Sitemap {
		if parent != "" && s.Path == parent {
			continue
		}
		var submitted int64
		for _, c := range s.Contents {
			submitted += atoi64(c.Submitted)
		}
		out = append(out, GSCSitemap{
			Path:           s.Path,
			Parent:         parent,
			IsIndex:        s.IsSitemapsIndex,
			IsPending:      s.IsPending,
			LastSubmitted:  s.LastSubmitted,
			LastDownloaded: s.LastDownloaded,
			Errors:         atoi64(s.Errors),
			Warnings:       atoi64(s.Warnings),
			Submitted:      submitted,
		})
	}
	return out, nil
}

// gscInspect asks the URL Inspection API for one URL's index status. The API allows 2,000
// inspections a day and 600 a minute per site; a 429 is passed through to the caller.
func (h *Handler) gscInspect(ctx context.Context, target string) (*GSCInspection, error) {
	var payload struct {
		InspectionResult struct {
			IndexStatusResult struct {
				Verdict         string `json:"verdict"`
				CoverageState   string `json:"coverageState"`
				IndexingState   string `json:"indexingState"`
				RobotsTxtState  string `json:"robotsTxtState"`
				PageFetchState  string `json:"pageFetchState"`
				LastCrawlTime   string `json:"lastCrawlTime"`
				GoogleCanonical string `json:"googleCanonical"`
				UserCanonical   string `json:"userCanonical"`
				CrawledAs       string `json:"crawledAs"`
			} `json:"indexStatusResult"`
		} `json:"inspectionResult"`
	}
	if err := h.post(ctx, gscScope, h.inspectURL, map[string]string{"inspectionUrl": target, "siteUrl": h.siteURL}, &payload); err != nil {
		return nil, fmt.Errorf("gsc url inspection api: %w", err)
	}
	r := payload.InspectionResult.IndexStatusResult
	return &GSCInspection{
		URL:             target,
		Verdict:         r.Verdict,
		CoverageState:   r.CoverageState,
		IndexingState:   r.IndexingState,
		RobotsTxtState:  r.RobotsTxtState,
		PageFetchState:  r.PageFetchState,
		LastCrawlTime:   r.LastCrawlTime,
		GoogleCanonical: r.GoogleCanonical,
		UserCanonical:   r.UserCanonical,
		CrawledAs:       r.CrawledAs,
	}, nil
}

func atoi64(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}
