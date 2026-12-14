package nas

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"

	"godsend/services/library"
)

type jobs struct{ worker *library.Jobs }

type jobDTO struct {
	ID         int64  `json:"id"`
	Full       bool   `json:"full"`
	Status     string `json:"status"`
	Started    string `json:"started"`
	DurationMS int64  `json:"durationMs"`
	Seen       int    `json:"seen"`
	Error      string `json:"error,omitempty"`
}

func publicJob(s *library.ScanJob) *jobDTO {
	if s == nil {
		return nil
	}
	return &jobDTO{s.ID, s.Full, s.Status, s.Started.Format(time.RFC3339Nano), s.DurationMS, s.Seen, s.Error}
}

func newJobs(idx *library.Index) (*jobs, error) {
	worker, err := library.NewJobs(idx)
	if err != nil {
		return nil, err
	}
	return &jobs{worker}, nil
}

func (j *jobs) close() { j.worker.Close() }

func (j *jobs) summary(ctx context.Context) (current, last *jobDTO, availability, confirmation string, err error) {
	c, l, a, proof, err := j.worker.Summary(ctx)
	return publicJob(c), publicJob(l), a, proof, err
}

func (j *jobs) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/scans", j.list)
	mux.HandleFunc("POST /api/v1/scans", j.start)
	mux.HandleFunc("GET /api/v1/scans/{id}", j.byID)
	mux.HandleFunc("POST /api/v1/scans/{id}/cancel", j.byID)
}

func (j *jobs) list(w http.ResponseWriter, r *http.Request) {
	history, err := j.worker.Recent(r.Context())
	if err != nil {
		fail(w, 500, "scan_history_failed")
		return
	}
	items := make([]*jobDTO, len(history))
	for i := range history {
		items[i] = publicJob(&history[i])
	}
	respond(w, 200, map[string]any{"items": items})
}

func (j *jobs) start(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Full              *bool  `json:"full"`
		AllowEmpty        bool   `json:"allowEmpty"`
		MountConfirmation string `json:"mountConfirmation"`
		AcceptMount       bool   `json:"acceptMount"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Full == nil {
		fail(w, 400, "invalid_scan")
		return
	}
	s, err := j.worker.Start(r.Context(), library.Options{Full: *input.Full, AllowEmpty: input.AllowEmpty, AcceptMount: input.AcceptMount, MountConfirmation: input.MountConfirmation})
	if errors.Is(err, library.ErrMountChanged) {
		fail(w, 409, "mount_changed")
		return
	}
	if errors.Is(err, library.ErrBusy) {
		fail(w, 409, "busy")
		return
	}
	if err != nil {
		fail(w, 500, "scan_start_failed")
		return
	}
	respond(w, 202, publicJob(&s))
}

func (j *jobs) byID(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		fail(w, 400, "invalid_scan")
		return
	}
	status := 200
	if r.Method == http.MethodPost {
		input := &struct{}{}
		if !decode(w, r, input) {
			return
		}
		if !j.worker.Cancel(id) {
			fail(w, 409, "not_running")
			return
		}
		status = 202
	}
	s, err := j.worker.Job(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		fail(w, 404, "scan_not_found")
		return
	}
	if err != nil {
		fail(w, 500, "scan_history_failed")
		return
	}
	respond(w, status, publicJob(&s))
}
