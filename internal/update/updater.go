package update

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

// Status is where an update the owner started stands, for the host page.
type Status struct {
	// State is "downloading", "restarting" or "failed"; "" before an update starts.
	State string `json:"state,omitempty"`
	Done  int64  `json:"done,omitempty"`
	Total int64  `json:"total,omitempty"`
	Error string `json:"error,omitempty"`
}

// ErrBusy is returned by Start while an update is already under way.
var ErrBusy = errors.New("an update is already under way")

// Updater downloads and checks a release when the owner asks for it, then
// hands the unpacked files to Ready, which stops the host and applies them.
type Updater struct {
	Install *Install
	// Client defaults to http.DefaultClient; the download is bounded by
	// Timeout instead of a client timeout, since archives are large.
	Client  *http.Client
	Timeout time.Duration
	// Ready is called once the new files are unpacked in stage and checked.
	Ready func(stage string, r *Release)

	mu     sync.Mutex
	status Status
}

// Status returns the current update's progress.
func (u *Updater) Status() Status {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.status
}

func (u *Updater) set(s Status) {
	u.mu.Lock()
	u.status = s
	u.mu.Unlock()
}

// Start downloads r in the background. It fails with ErrBusy while an
// earlier Start is downloading or restarting; after a failure it may be
// called again.
func (u *Updater) Start(r *Release) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.status.State == "downloading" || u.status.State == "restarting" {
		return ErrBusy
	}
	u.status = Status{State: "downloading"}
	go u.run(r)
	return nil
}

func (u *Updater) run(r *Release) {
	timeout := u.Timeout
	if timeout == 0 {
		timeout = 15 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	client := u.Client
	if client == nil {
		client = http.DefaultClient
	}
	stage, err := u.Install.Download(ctx, client, r, func(done, total int64) {
		u.set(Status{State: "downloading", Done: done, Total: total})
	})
	if err != nil {
		u.set(Status{State: "failed", Error: err.Error()})
		return
	}
	u.set(Status{State: "restarting"})
	u.Ready(stage, r)
}
