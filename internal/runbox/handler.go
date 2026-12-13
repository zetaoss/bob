// Package runbox runs code blocks from wiki pages in throwaway containers on a Docker daemon (moved
// from the runbox service). Each request gets a fresh container of the language's image.
package runbox

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"

	"bob/internal/config"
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

// DockerStatus describes the remote Docker daemon, volumes, and cached runbox images.
type DockerStatus struct {
	Name                 string            `json:"name"`
	ServerVersion        string            `json:"server_version"`
	Driver               string            `json:"driver"`
	DockerRootDir        string            `json:"docker_root_dir"`
	NCPU                 int               `json:"ncpu"`
	MemTotal             int64             `json:"mem_total"`
	Containers           int               `json:"containers"`
	ContainersRunning    int               `json:"containers_running"`
	Volumes              int               `json:"volumes"`
	RuncontainersVersion string            `json:"runcontainers_version"`
	LayersSize           int64             `json:"layers_size"`
	Images               []DockerImageInfo `json:"images"`
}

// DockerImageInfo describes one image returned by Docker's image disk usage API.
type DockerImageInfo struct {
	Tags       []string `json:"tags"`
	Size       int64    `json:"size"`
	SharedSize int64    `json:"shared_size"`
	Containers int64    `json:"containers"`
}

func (h *Handler) dockerStatus(r *http.Request) (any, error) {
	ctx := r.Context()
	info, err := h.box.docker.info(ctx)
	if err != nil {
		return nil, err
	}
	df, err := h.box.docker.imageDiskUsage(ctx)
	if err != nil {
		return nil, err
	}
	vols, err := h.box.docker.volumeCount(ctx)
	if err != nil {
		return nil, err
	}

	images := make([]DockerImageInfo, 0, len(df.Images))
	for _, img := range df.Images {
		tags := slices.Clone(img.RepoTags)
		if tags == nil {
			tags = []string{}
		} else {
			slices.Sort(tags)
		}
		images = append(images, DockerImageInfo{
			Tags:       tags,
			Size:       img.Size,
			SharedSize: img.SharedSize,
			Containers: img.Containers,
		})
	}
	slices.SortFunc(images, func(a, b DockerImageInfo) int {
		var ta, tb string
		if len(a.Tags) > 0 {
			ta = a.Tags[0]
		}
		if len(b.Tags) > 0 {
			tb = b.Tags[0]
		}
		return cmp.Or(cmp.Compare(ta, tb), cmp.Compare(a.Size, b.Size))
	})

	return DockerStatus{
		Name:                 info.Name,
		ServerVersion:        info.ServerVersion,
		Driver:               info.Driver,
		DockerRootDir:        info.DockerRootDir,
		NCPU:                 info.NCPU,
		MemTotal:             info.MemTotal,
		Containers:           info.Containers,
		ContainersRunning:    info.ContainersRunning,
		Volumes:              vols,
		RuncontainersVersion: RuncontainersVersion(),
		LayersSize:           df.LayersSize,
		Images:               images,
	}, nil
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
