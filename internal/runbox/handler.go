// Package runbox runs code blocks from wiki pages in throwaway containers on a Docker daemon (moved
// from the runbox service). Each request gets a fresh container of the language's image.
package runbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"bob/internal/config"
)

var (
	dockerInfoTimeout      = 10 * time.Second
	dockerDiskUsageTimeout = 10 * time.Second
)

// requestError is a bad request; its message is returned as is.
type requestError string

func (e requestError) Error() string { return string(e) }

const (
	ErrNoFiles         requestError = "no files"
	ErrNoSources       requestError = "no sources"
	ErrInvalidLanguage requestError = "invalid language"
)

const maxRequestBytes = 4 << 20

type Handler struct {
	box *box
	log *slog.Logger
}

func NewHandler(cfg config.RunboxConfig, log *slog.Logger) (*Handler, error) {
	d, err := newDocker(cfg)
	if err != nil {
		return nil, err
	}
	return &Handler{box: &box{docker: d, log: log}, log: log}, nil
}

// ServeHTTP answers GET /docker, POST /lang, and POST /notebook.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var (
		method string
		fn     func(*http.Request) (any, error)
	)
	switch r.URL.Path {
	case "/docker":
		method, fn = http.MethodGet, h.dockerStatus
	case "/lang":
		method, fn = http.MethodPost, h.lang
	case "/notebook":
		method, fn = http.MethodPost, h.notebook
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if r.Method != method {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	}

	result, err := fn(r)
	var reqErr requestError
	switch {
	case errors.As(err, &reqErr):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": reqErr.Error()})
	case err != nil:
		h.log.Error("runbox failed", "path", r.URL.Path, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("runbox: %v", err)})
	default:
		writeJSON(w, http.StatusOK, result)
	}
}

// DockerStatus summarizes the remote Docker daemon and disk usage from /info and /system/df.
type DockerStatus struct {
	Name                 string `json:"name"`
	ServerVersion        string `json:"server_version"`
	DockerRootDir        string `json:"docker_root_dir"`
	RuncontainersVersion string `json:"runcontainers_version"`
	Images               int    `json:"images"`
	Containers           int    `json:"containers"`
	Volumes              *int   `json:"volumes,omitempty"`
	BuildCache           *int   `json:"build_cache,omitempty"`
	DockerSystemSize     *int64 `json:"docker_system_size,omitempty"`
	DiskUsageError       string `json:"disk_usage_error,omitempty"`
}

func (h *Handler) dockerStatus(r *http.Request) (any, error) {
	ctx := r.Context()
	infoCtx, infoCancel := context.WithTimeout(ctx, dockerInfoTimeout)
	defer infoCancel()
	info, err := h.box.docker.info(infoCtx)
	if err != nil {
		return nil, err
	}
	status := DockerStatus{
		Name:                 info.Name,
		ServerVersion:        info.ServerVersion,
		DockerRootDir:        info.DockerRootDir,
		RuncontainersVersion: RuncontainersVersion(),
		Images:               info.Images,
		Containers:           info.Containers,
	}

	dfCtx, cancel := context.WithTimeout(ctx, dockerDiskUsageTimeout)
	defer cancel()
	df, err := h.box.docker.diskUsage(dfCtx)
	if err != nil {
		h.log.Warn("runbox: docker disk usage failed", "err", err)
		status.DiskUsageError = err.Error()
		return status, nil
	}

	total := df.LayersSize
	for _, c := range df.Containers {
		if c.SizeRw > 0 {
			total += c.SizeRw
		}
	}
	for _, v := range df.Volumes {
		if v.UsageData.Size > 0 {
			total += v.UsageData.Size
		}
	}
	for _, b := range df.BuildCache {
		if b.Size > 0 {
			total += b.Size
		}
	}

	vols := len(df.Volumes)
	bc := len(df.BuildCache)
	status.Images = len(df.Images)
	status.Containers = len(df.Containers)
	status.Volumes = &vols
	status.BuildCache = &bc
	status.DockerSystemSize = &total
	return status, nil
}

func (h *Handler) lang(r *http.Request) (any, error) {
	var in LangInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return nil, requestError(err.Error())
	}
	opts, err := langBoxOpts(in)
	if err != nil {
		return nil, err
	}
	res, err := h.box.run(r.Context(), opts)
	if err != nil {
		return nil, err
	}
	return toLangResult(res), nil
}

func (h *Handler) notebook(r *http.Request) (any, error) {
	var in NotebookInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return nil, requestError(err.Error())
	}
	opts, err := notebookBoxOpts(in)
	if err != nil {
		return nil, err
	}
	res, err := h.box.run(r.Context(), opts)
	if err != nil {
		return nil, err
	}
	return toNotebookResult(res)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
