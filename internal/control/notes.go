package control

import (
	"slices"
	"strings"
	"time"

	"github.com/eghansah/orchestrator/pkg/types"
)

// A note is something the leader remembers about a workload to explain its
// state later (InspectWorkload, a failed release). Notes live in memory only:
// they are messages, not state, and are lost with the leader.
type note struct {
	Reason string
	At     time.Time
	Count  uint32
}

// setPlaceError remembers why a workload last failed to start, counting
// consecutive failures, or forgets it with an empty reason.
func (s *Server) setPlaceError(id, reason string) {
	s.placingMu.Lock()
	defer s.placingMu.Unlock()
	if reason == "" {
		delete(s.placeErrors, id)
		return
	}
	if s.placeErrors == nil {
		s.placeErrors = make(map[string]note)
	}
	s.placeErrors[id] = note{Reason: reason, At: time.Now(), Count: s.placeErrors[id].Count + 1}
}

// placeError is the reason a workload last failed to start, or "".
func (s *Server) placeError(id string) string {
	return s.placeNote(id).Reason
}

func (s *Server) placeNote(id string) note {
	s.placingMu.Lock()
	defer s.placingMu.Unlock()
	return s.placeErrors[id]
}

// noteRetry records why the reconciler re-placed a workload that had started,
// such as a stack service that exited. Count grows until clearRetry.
func (s *Server) noteRetry(id, reason string) {
	s.placingMu.Lock()
	defer s.placingMu.Unlock()
	if s.retries == nil {
		s.retries = make(map[string]note)
	}
	s.retries[id] = note{Reason: reason, At: time.Now(), Count: s.retries[id].Count + 1}
}

// clearRetry forgets the retry note once the workload is healthy again.
func (s *Server) clearRetry(id string) {
	s.placingMu.Lock()
	defer s.placingMu.Unlock()
	delete(s.retries, id)
}

func (s *Server) retryNote(id string) note {
	s.placingMu.Lock()
	defer s.placingMu.Unlock()
	return s.retries[id]
}

// setDrainBlock remembers why a workload has not left its drained node, or
// forgets it with an empty reason.
func (s *Server) setDrainBlock(id, reason string) {
	s.placingMu.Lock()
	defer s.placingMu.Unlock()
	if reason == "" {
		delete(s.drainBlocks, id)
		return
	}
	if s.drainBlocks == nil {
		s.drainBlocks = make(map[string]string)
	}
	s.drainBlocks[id] = reason
}

func (s *Server) drainBlock(id string) string {
	s.placingMu.Lock()
	defer s.placingMu.Unlock()
	return s.drainBlocks[id]
}

// pruneNotes drops notes of workloads that no longer exist.
func (s *Server) pruneNotes(exists func(id string) bool) {
	s.placingMu.Lock()
	defer s.placingMu.Unlock()
	for id := range s.placeErrors {
		if !exists(id) {
			delete(s.placeErrors, id)
		}
	}
	for id := range s.drainBlocks {
		if !exists(id) {
			delete(s.drainBlocks, id)
		}
	}
	for id := range s.retries {
		if !exists(id) {
			delete(s.retries, id)
		}
	}
}

// minRedactLen is the shortest secret value that is masked. A shorter one
// would also mask unrelated text, and cannot be told apart from it.
const minRedactLen = 4

// secretValues lists the values the leader resolved into placed that are not
// in committed: secrets and config copied into environment variables and
// files, and the one-time logins for workload secrets.
func secretValues(committed, placed types.Workload) []string {
	var vals []string
	add := func(v string) {
		if len(v) >= minRedactLen {
			vals = append(vals, v)
		}
	}
	for _, f := range placed.ResolvedSecretFiles {
		add(f.Plaintext)
	}
	if placed.Stack != nil {
		for _, kv := range placed.Stack.ResolvedEnv {
			if _, v, ok := strings.Cut(kv, "="); ok {
				add(v)
			}
		}
	}
	if placed.Container != nil {
		var had []string
		if committed.Container != nil {
			had = committed.Container.Env
		}
		for _, kv := range placed.Container.Env {
			if slices.Contains(had, kv) {
				continue
			}
			if _, v, ok := strings.Cut(kv, "="); ok {
				add(v)
			}
		}
	}
	if placed.SecretFetch != nil {
		for _, l := range placed.SecretFetch.Logins {
			add(l.WrapToken)
			add(l.RoleID)
		}
	}
	return vals
}

// redactSecrets masks every secret value in msg. Errors from nerdctl are
// passed on in its own words, which can echo a command line or a file.
func redactSecrets(msg string, values []string) string {
	// Longest first, so a value that contains another is masked whole.
	sorted := slices.SortedFunc(slices.Values(values), func(a, b string) int { return len(b) - len(a) })
	for _, v := range sorted {
		msg = strings.ReplaceAll(msg, v, "***")
	}
	return msg
}
