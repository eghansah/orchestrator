package types

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ReleaseHistory is how many releases an app keeps, besides the live one.
const ReleaseHistory = 20

// App is a deployed application and its release history.
type App struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	// LastNumber is the highest release number used; numbers are not reused.
	LastNumber uint32 `json:"last_number"`
	// Live is the number of the release now serving, 0 if none has gone live.
	Live     uint32    `json:"live,omitempty"`
	Releases []Release `json:"releases,omitempty"` // oldest first
	// Detached means the app's objects are no longer managed by it.
	Detached bool `json:"detached,omitempty"`
	// Removing means its objects are being taken down; then the record goes.
	Removing bool `json:"removing,omitempty"`
}

// AppObjectID is the ID of the workload and of the ingress rule an app owns.
// It is fixed, so that a retry finds them instead of creating others.
func AppObjectID(app string) string { return "app-" + app }

// Release is one attempt to deploy an app. Everything needed to carry it out
// or return to it is here, so a new leader can resume it.
type Release struct {
	Number   uint32      `json:"number"`
	Manifest AppManifest `json:"manifest"`
	// Image is Manifest.Image pinned to the digest it had when deployed, so
	// that a moved tag cannot change what an old release means.
	Image     string        `json:"image"`
	Commit    string        `json:"commit,omitempty"`
	Status    ReleaseStatus `json:"status"`
	Error     string        `json:"error,omitempty"`
	Deadline  time.Time     `json:"deadline,omitzero"`
	CreatedAt time.Time     `json:"created_at"`
	UpdatedAt time.Time     `json:"updated_at"`
	// AutoRollback says to restore the live release if this one fails.
	AutoRollback bool `json:"auto_rollback,omitempty"`
	// RollbackOf is the release this one restores, 0 for a new deploy.
	RollbackOf uint32 `json:"rollback_of,omitempty"`
}

// ReleaseStatus is where a release is in its life.
type ReleaseStatus string

const (
	ReleasePending   ReleaseStatus = "pending"   // recorded, not started
	ReleaseDeploying ReleaseStatus = "deploying" // being rolled out
	ReleaseLive      ReleaseStatus = "live"      // became healthy
	ReleaseFailed    ReleaseStatus = "failed"
	ReleaseCancelled ReleaseStatus = "cancelled"
)

// Finished reports whether the status can no longer change.
func (s ReleaseStatus) Finished() bool { return s != ReleasePending && s != ReleaseDeploying }

// CanBecome reports whether a release may move from s to next.
func (s ReleaseStatus) CanBecome(next ReleaseStatus) bool {
	switch s {
	case ReleasePending:
		return next == ReleaseDeploying || next == ReleaseFailed || next == ReleaseCancelled
	case ReleaseDeploying:
		return next == ReleaseLive || next == ReleaseFailed || next == ReleaseCancelled
	}
	return false
}

// InFlight returns the app's unfinished release. There is at most one.
func (a App) InFlight() (Release, bool) {
	i := slices.IndexFunc(a.Releases, func(r Release) bool { return !r.Status.Finished() })
	if i < 0 {
		return Release{}, false
	}
	return a.Releases[i], true
}

// AppManifest is what an app asks for, as given at deploy time.
type AppManifest struct {
	Name     string            `json:"name"`
	Image    string            `json:"image"`
	Port     uint32            `json:"port,omitempty"`
	Health   string            `json:"health,omitempty"` // HTTP path
	Replicas int               `json:"replicas,omitempty"`
	Domain   string            `json:"domain,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	// Secrets names the files each instance gets. Service is always empty.
	Secrets []ServiceSecret `json:"secrets,omitempty" yaml:"secrets,omitempty"`
	// See ContainerSpec.CPUMillis.
	CPUMillis   uint32 `json:"cpu_millis,omitempty" yaml:"cpu_millis,omitempty"`
	MemoryBytes uint64 `json:"memory_bytes,omitempty" yaml:"memory_bytes,omitempty"`
}

// Container labels the orchestrator sets on an app's containers.
const (
	LabelApp     = "orchestrator.app"
	LabelRelease = "orchestrator.release"
	LabelHealth  = "orchestrator.health" // HTTP path to probe
)

// Values of ActualContainer.Health; "" means not yet known or not checked.
const (
	Healthy   = "healthy"
	Unhealthy = "unhealthy"
)

// A health path travels in a container label, which cannot hold a comma.
var healthPathRe = regexp.MustCompile(`^/[A-Za-z0-9._~/?=&%-]{0,255}$`)

// An app's name becomes a workload, container and mesh DNS name.
var appNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Validate checks what can be checked without the cluster.
func (m AppManifest) Validate() error {
	switch {
	case !appNameRe.MatchString(m.Name):
		return fmt.Errorf("invalid app name %q: use up to 63 lower-case letters, digits and '-', not starting or ending with '-'", m.Name)
	case m.Image == "":
		return errors.New("an image is required")
	case m.Port > 65535:
		return fmt.Errorf("invalid port %d", m.Port)
	case m.Replicas < 0:
		return fmt.Errorf("invalid replica count %d", m.Replicas)
	case m.Health != "" && (!healthPathRe.MatchString(m.Health) || m.Port == 0):
		return errors.New("health must be a plain URL path starting with '/', and needs a port")
	case m.Domain != "" && (ValidateIngressHost(m.Domain) != nil || strings.ContainsAny(m.Domain, ":*") || m.Port == 0):
		return errors.New("domain must be a plain host name, and needs a port")
	case ValidateLimits(m.CPUMillis, m.MemoryBytes) != nil:
		return ValidateLimits(m.CPUMillis, m.MemoryBytes)
	case len(m.Secrets) > 0:
		var env []string
		for name := range m.Env {
			env = append(env, name+"=")
		}
		return ValidateWorkloadSecrets(Workload{Kind: KindContainer, Container: &ContainerSpec{Name: m.Name, Env: env, Secrets: m.Secrets}})
	}
	return nil
}
