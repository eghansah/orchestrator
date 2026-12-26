package raft

import (
	"errors"
	"fmt"

	"github.com/eghansah/orchestrator/pkg/types"
)

// maxMTLSAudit bounds the audit trail kept in cluster state. Every change is
// also logged by the leader.
const maxMTLSAudit = 1000

type mtlsSettingsChange struct {
	Settings types.MTLSSettings   `json:"settings"`
	Audit    types.MTLSAuditEntry `json:"audit"`
}

type mtlsPolicyChange struct {
	Policy types.MTLSPolicy     `json:"policy"`
	Audit  types.MTLSAuditEntry `json:"audit"`
}

var mtlsModeRank = map[types.MTLSMode]int{types.MTLSOff: 0, types.MTLSPermissive: 1, types.MTLSStrict: 2}

func (f *fsm) setMTLS(p mtlsSettingsChange) error {
	next := p.Settings.Normalized()
	if err := next.Validate(); err != nil {
		return err
	}
	signing := 0
	for _, ca := range next.CAs {
		if ca.Signing {
			signing++
		}
	}
	if next.Mode != types.MTLSOff && signing != 1 {
		return errors.New("exactly one workload CA must be signing")
	}
	if prev := f.state.MTLS; prev != nil && prev.ProhibitOptOut && next.ProhibitOptOut &&
		mtlsModeRank[next.Mode] < mtlsModeRank[prev.Mode] {
		return fmt.Errorf("opt-outs are prohibited, so mTLS mode cannot be lowered from %s; lift the prohibition first", prev.Mode)
	}
	f.state.MTLS = &next
	f.auditMTLS(p.Audit)
	return nil
}

func (f *fsm) setMTLSPolicy(p mtlsPolicyChange) error {
	if p.Policy.Service == "" {
		return errors.New("policy names no service")
	}
	if p.Policy.InboundOptOut && f.state.MTLS != nil && f.state.MTLS.ProhibitOptOut {
		return errors.New("this cluster prohibits opting out of mTLS")
	}
	if f.state.MTLSPolicies == nil {
		f.state.MTLSPolicies = map[string]types.MTLSPolicy{}
	}
	f.state.MTLSPolicies[p.Policy.Service] = p.Policy
	f.auditMTLS(p.Audit)
	return nil
}

func (f *fsm) auditMTLS(e types.MTLSAuditEntry) {
	f.state.MTLSAudit = append(f.state.MTLSAudit, e)
	if n := len(f.state.MTLSAudit) - maxMTLSAudit; n > 0 {
		f.state.MTLSAudit = f.state.MTLSAudit[n:]
	}
}

// SetMTLSSettings writes the workload mTLS settings.
func (p *Peer) SetMTLSSettings(s types.MTLSSettings, audit types.MTLSAuditEntry) error {
	return p.apply(cmdSetMTLS, mtlsSettingsChange{s, audit})
}

// SetMTLSPolicy writes one service's mTLS policy.
func (p *Peer) SetMTLSPolicy(policy types.MTLSPolicy, audit types.MTLSAuditEntry) error {
	return p.apply(cmdSetMTLSPolicy, mtlsPolicyChange{policy, audit})
}
