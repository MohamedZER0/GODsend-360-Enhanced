package nas

import (
	"context"
	"net/http"
	"sync"
	"time"

	"godsend/internal/xbox"
	"godsend/services/library"
)

type consoleReader interface {
	Configured() bool
	Configure(string, string) error
	Remove() error
	Test(context.Context) error
	Inventory(context.Context) (xbox.Inventory, error)
}

// The sole destination comes from the deployment. Only explicit POST requests
// can perform I/O with it. No background refresh or credentials in snapshots.
type Console struct {
	mu       sync.Mutex
	reader   consoleReader
	endpoint string
	status   string
	snapshot *xbox.Inventory
	observed time.Time
}

func OpenConsole(dir, endpoint, passive string) (*Console, error) {
	reader, err := xbox.Open(dir, endpoint, passive)
	if err != nil {
		return nil, err
	}
	return &Console{reader: reader, endpoint: endpoint}, nil
}

type consoleState struct {
	Enabled    bool              `json:"enabled"`
	Configured bool              `json:"configured"`
	Endpoint   string            `json:"endpoint"`
	Status     string            `json:"status"`
	Inventory  *xbox.Inventory   `json:"inventory,omitempty"`
	Comparison []xbox.Comparison `json:"comparison,omitempty"`
	Observed   string            `json:"observed,omitempty"`
}

const consolePath = "/api/v1/xbox"

func (c *Console) register(mux *http.ServeMux, idx *library.Index, j *jobs) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		if !c.mu.TryLock() {
			fail(w, 409, "xbox_busy")
			return
		}
		defer c.mu.Unlock()
		if r.URL.RawQuery != "" {
			fail(w, 400, "invalid_request")
			return
		}
		ctx := r.Context()
		action := r.URL.Path[len(consolePath):]
		if action != "" && action != "/remove" && c.endpoint == "" {
			fail(w, 409, "xbox_disabled")
			return
		}
		if action != "" && action != "/configure" && action != "/remove" && !c.reader.Configured() {
			fail(w, 409, "xbox_unconfigured")
			return
		}
		switch action {
		case "/configure":
			var body struct{ Username, Password string }
			if !decode(w, r, &body) {
				return
			}
			if c.reader.Configure(body.Username, body.Password) != nil {
				fail(w, 400, "invalid_credentials")
				return
			}
			c.status, c.snapshot = "configured", nil
		case "/test", "/inventory", "/remove":
			if !decode(w, r, &struct{}{}) {
				return
			}
			c.snapshot, c.status = nil, "failed"
			var err error
			switch action {
			case "/remove":
				err = c.reader.Remove()
			case "/test":
				err = c.reader.Test(ctx)
			case "/inventory":
				var inv xbox.Inventory
				inv, err = c.reader.Inventory(ctx)
				if err == nil {
					c.snapshot, c.observed = &inv, time.Now().UTC()
				}
			}
			if err != nil {
				fail(w, 502, "xbox_failed")
				return
			}
			c.status = "connected"
		case "/plan":
			var body struct {
				Drive      string
				PackageIDs []int64
			}
			if !decode(w, r, &body) {
				return
			}
			if c.snapshot == nil || time.Since(c.observed) > 15*time.Minute {
				fail(w, 409, "inventory_required")
				return
			}
			active, _, mount, _, err := j.summary(ctx)
			if err != nil || mount != "available" || active != nil {
				fail(w, 409, "catalog_unavailable")
				return
			}
			plan, err := xbox.Preview(ctx, idx, *c.snapshot, body.Drive, body.PackageIDs)
			if err != nil {
				fail(w, 400, "invalid_plan")
				return
			}
			respond(w, 200, struct {
				Console string `json:"console"`
				xbox.Plan
			}{c.endpoint, plan})
			return
		}
		state := consoleState{Enabled: c.endpoint != "", Configured: c.reader.Configured(), Endpoint: c.endpoint, Status: c.status, Inventory: c.snapshot}
		switch {
		case !state.Enabled:
			state.Status = "disabled"
		case !state.Configured:
			state.Status = "unconfigured"
		case state.Status == "":
			state.Status = "configured"
		}
		if c.snapshot != nil {
			comparisons, err := xbox.Compare(ctx, idx, *c.snapshot)
			if err != nil {
				fail(w, 503, "catalog_unavailable")
				return
			}
			state.Comparison = comparisons
			state.Observed = c.observed.Format(time.RFC3339)
		}
		respond(w, 200, state)
	}
	mux.HandleFunc("GET "+consolePath, handler)
	for _, action := range []string{"configure", "remove", "test", "inventory", "plan"} {
		mux.HandleFunc("POST "+consolePath+"/"+action, handler)
	}
}
