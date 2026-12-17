package raft

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

type releaseCreate struct {
	App     string        `json:"app"`
	Release types.Release `json:"release"` // Number is assigned on apply
}

type releaseUpdate struct {
	App    string              `json:"app"`
	Number uint32              `json:"number"`
	From   types.ReleaseStatus `json:"from"`
	To     types.ReleaseStatus `json:"to"`
	Error  string              `json:"error,omitempty"`
	// Deadline is when a deploying release is given up on.
	Deadline time.Time `json:"deadline,omitzero"`
	At       time.Time `json:"at"`
}

// CreateRelease records a new pending release, creating the app if needed, and
// returns it with its number. An app has one unfinished release at a time.
func (p *Peer) CreateRelease(app string, r types.Release) (types.Release, error) {
	if err := p.apply(cmdCreateRelease, releaseCreate{App: app, Release: r}); err != nil {
		return types.Release{}, err
	}
	// The new release is the only unfinished one, and the leader is the only
	// writer.
	stored, ok := p.State().Apps[app].InFlight()
	if !ok {
		return types.Release{}, fmt.Errorf("app %q: the new release has already finished", app)
	}
	return stored, nil
}

// UpdateRelease moves a release from one status to the next. It is refused if
// the release is no longer in status from, so that a leader acting on old
// state cannot undo a later decision.
func (p *Peer) UpdateRelease(app string, number uint32, from, to types.ReleaseStatus, reason string, deadline time.Time) error {
	return p.apply(cmdUpdateRelease, releaseUpdate{App: app, Number: number, From: from, To: to,
		Error: reason, Deadline: deadline, At: time.Now()})
}

type appState struct {
	App      string    `json:"app"`
	Detached bool      `json:"detached,omitempty"`
	Removing bool      `json:"removing,omitempty"`
	At       time.Time `json:"at"`
}

// SetAppState detaches an app or marks it for removal. Either cancels an
// unfinished release.
func (p *Peer) SetAppState(app string, detached, removing bool) error {
	return p.apply(cmdSetAppState, appState{App: app, Detached: detached, Removing: removing, At: time.Now()})
}

// RemoveApp forgets an app that was marked for removal.
func (p *Peer) RemoveApp(app string) error { return p.apply(cmdRemoveApp, app) }

func (f *fsm) applySetAppState(data []byte) error {
	var c appState
	if err := json.Unmarshal(data, &c); err != nil {
		return err
	}
	app, ok := f.state.Apps[c.App]
	if !ok {
		return fmt.Errorf("no app %q", c.App)
	}
	app.Detached, app.Removing = c.Detached, c.Removing
	for i, r := range app.Releases {
		if !r.Status.Finished() {
			app.Releases[i].Status, app.Releases[i].UpdatedAt = types.ReleaseCancelled, c.At
			app.Releases[i].Error = "the app was detached or removed"
		}
	}
	f.state.Apps[c.App] = app
	return nil
}

// applyCreateRelease and applyUpdateRelease run inside the state machine, so
// they take every value from the command.
func (f *fsm) applyCreateRelease(data []byte) error {
	var c releaseCreate
	if err := json.Unmarshal(data, &c); err != nil {
		return err
	}
	app, ok := f.state.Apps[c.App]
	if !ok {
		app = types.App{Name: c.App, CreatedAt: c.Release.CreatedAt}
	}
	if app.Removing {
		return fmt.Errorf("app %q is being removed; try again once it is gone", c.App)
	}
	if app.Detached {
		// Managing it again would adopt whatever now has its ID.
		_, workload := f.state.Workloads[types.AppObjectID(c.App)]
		_, rule := f.state.IngressRules[types.AppObjectID(c.App)]
		if workload || rule {
			return fmt.Errorf("app %q was detached and its workload or ingress rule still exists; remove them, or use another name", c.App)
		}
		app.Detached = false
	}
	if r, busy := app.InFlight(); busy {
		return fmt.Errorf("app %q: release %d is still %s", c.App, r.Number, r.Status)
	}
	app.LastNumber++
	c.Release.Number = app.LastNumber
	c.Release.Status = types.ReleasePending
	app.Releases = pruneReleases(append(app.Releases, c.Release), app.Live)
	if f.state.Apps == nil {
		f.state.Apps = make(map[string]types.App)
	}
	f.state.Apps[c.App] = app
	return nil
}

func (f *fsm) applyUpdateRelease(data []byte) error {
	var u releaseUpdate
	if err := json.Unmarshal(data, &u); err != nil {
		return err
	}
	app := f.state.Apps[u.App]
	i := slices.IndexFunc(app.Releases, func(r types.Release) bool { return r.Number == u.Number })
	if i < 0 {
		return fmt.Errorf("app %q has no release %d", u.App, u.Number)
	}
	r := app.Releases[i]
	if r.Status != u.From || !r.Status.CanBecome(u.To) {
		return fmt.Errorf("app %q release %d is %s; it cannot go from %s to %s", u.App, u.Number, r.Status, u.From, u.To)
	}
	r.Status, r.Error, r.Deadline, r.UpdatedAt = u.To, u.Error, u.Deadline, u.At
	app.Releases[i] = r
	if u.To == types.ReleaseLive {
		app.Live = r.Number
	}
	f.state.Apps[u.App] = app
	return nil
}

// pruneReleases keeps the newest ReleaseHistory releases, and the live one
// however old, since it is what a rollback returns to.
func pruneReleases(releases []types.Release, live uint32) []types.Release {
	excess := len(releases) - types.ReleaseHistory
	return slices.DeleteFunc(releases, func(r types.Release) bool {
		if excess <= 0 || r.Number == live || !r.Status.Finished() {
			return false
		}
		excess--
		return true
	})
}
