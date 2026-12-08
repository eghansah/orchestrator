package types

// Lifetime of definitions and workload secrets; see
// docs/workload-secrets-design.md.

import "time"

// DeletedItemRetention is how long an item deleted from Deleted items can
// still be restored before it is purged.
const DeletedItemRetention = 30 * 24 * time.Hour

// DeletedItem is a deleted definition, or the secrets left by a removed
// workload that had no definition. Its name stays reserved until it is purged.
type DeletedItem struct {
	Name      string
	Template  *WorkloadTemplate // nil for a workload without a definition
	DeletedAt time.Time
	PurgeAt   time.Time // zero until it is deleted from Deleted items
}

// SecretRecord lists what the orchestrator has put in OpenBao for the workload
// of this name. It keeps its own list because it may not list those paths.
// Names only, never values.
type SecretRecord struct {
	Name     string
	Services map[string]map[string]SecretScope // service ("" for a container) → secret name → scope
}

// HasOwnSecrets reports whether any value exists only in this workload's paths.
// Copies of global secrets can be made again; these cannot.
func (r SecretRecord) HasOwnSecrets() bool {
	for _, secrets := range r.Services {
		for _, scope := range secrets {
			if scope == SecretScopeWorkload {
				return true
			}
		}
	}
	return false
}

// SecretOwnerName is the name w's secrets are kept under. Replicas share their
// parent's.
func (w Workload) SecretOwnerName() string {
	if w.GroupName != "" {
		return w.GroupName
	}
	return w.Name()
}
