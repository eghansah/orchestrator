package raft

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/eghansah/orchestrator/pkg/types"
)

// commandProtocol is the protocol version every member must have reported
// before the leader writes a command. 0 marks commands that shipped in v0.1.12
// or earlier, or that the version reporting itself depends on. Every cmdType
// must be listed; a test enforces it.
var commandProtocol = map[cmdType]uint32{
	cmdApplyWorkload: 0, cmdRemoveWorkload: 0, cmdRegisterNode: 0, cmdAssignWorkload: 0,
	cmdApplyIngress: 0, cmdRemoveIngress: 0, cmdApplyService: 0, cmdRemoveService: 0,
	cmdApplyDomain: 0, cmdRemoveDomain: 0, cmdApplyUser: 0, cmdRemoveUser: 0,
	cmdApplyRegistry: 0, cmdRemoveRegistry: 0, cmdApplyTemplate: 0, cmdRemoveTemplate: 0,
	cmdApplySecret: 0, cmdRemoveSecret: 0, cmdSetOpenBaoConfig: 0, cmdApplyTrustedCA: 0,
	cmdRemoveTrustedCA: 0, cmdApplyConfigValue: 0, cmdRemoveConfigValue: 0, cmdApplyCronJob: 0,
	cmdRemoveCronJob: 0, cmdClaimCronFiring: 0, cmdMarkCronFiringRunning: 0, cmdApplyCronFiringResult: 0,

	cmdApplyHeadlessService: 1, cmdRemoveHeadlessService: 1, cmdSetIngressTLSPolicy: 1,
	cmdDeleteTemplate: 1, cmdAddDeletedItem: 1, cmdSchedulePurge: 1, cmdRestoreDeletedItem: 1,
	cmdPurgeDeletedItem: 1, cmdRecordSecrets: 1, cmdForgetSecrets: 1, cmdRemoveSecretRecord: 1,
	cmdRemoveNode: 1,

	cmdWriteWorkload: 2,

	cmdCreateRelease: 4, cmdUpdateRelease: 4,

	cmdSetAppState: 5, cmdRemoveApp: 5,

	cmdApplyAPIToken: 7, cmdRemoveAPIToken: 7,

	cmdSetMeshCIDR: 8,

	cmdSetMTLS: MTLSProtocol, cmdSetMTLSPolicy: MTLSProtocol,
}

// ACMEProtocol is the first protocol version that stores ACME domain state.
const ACMEProtocol uint32 = 6

// AppSecretsProtocol is the first protocol version that stores the secrets an
// app declares.
const AppSecretsProtocol uint32 = 9

// ResourcesProtocol is the first protocol version that stores and enforces CPU
// and memory limits.
const ResourcesProtocol uint32 = 10

// MTLSProtocol is the first protocol version that runs workload mTLS proxies.
const MTLSProtocol uint32 = 11

// EnvSecretsProtocol is the first protocol version whose nodes set a secret's
// environment variable.
const EnvSecretsProtocol uint32 = 12

// requiredProtocol also covers newer data carried by an older command, where
// an older node dropping it would matter: declared workload secrets and
// OpenBao-managed certificates.
func requiredProtocol(t cmdType, payload any) uint32 {
	required := commandProtocol[t]
	var secrets bool
	limits := func(c *types.ContainerSpec) bool { return c != nil && (c.CPUMillis != 0 || c.MemoryBytes != 0) }
	if w, ok := payload.(workloadWrite); ok {
		payload = w.Workload
	}
	switch p := payload.(type) {
	case releaseCreate:
		if len(p.Release.Manifest.Secrets) > 0 {
			required = max(required, AppSecretsProtocol)
		}
		if types.EnvSecrets(p.Release.Manifest.Secrets) {
			required = max(required, EnvSecretsProtocol)
		}
		if p.Release.Manifest.CPUMillis != 0 || p.Release.Manifest.MemoryBytes != 0 {
			required = max(required, ResourcesProtocol)
		}
	case types.Workload:
		if limits(p.Container) {
			required = max(required, ResourcesProtocol)
		}
		secrets = (p.Container != nil && len(p.Container.Secrets) > 0) || (p.Stack != nil && len(p.Stack.Secrets) > 0)
		if p.Container != nil && types.EnvSecrets(p.Container.Secrets) ||
			p.Stack != nil && types.EnvSecrets(p.Stack.Secrets) {
			required = max(required, EnvSecretsProtocol)
		}
	case types.WorkloadTemplate:
		if limits(p.Container) {
			required = max(required, ResourcesProtocol)
		}
		secrets = (p.Container != nil && len(p.Container.Secrets) > 0) || (p.Stack != nil && len(p.Stack.Secrets) > 0)
		if p.Container != nil && types.EnvSecrets(p.Container.Secrets) ||
			p.Stack != nil && types.EnvSecrets(p.Stack.Secrets) {
			required = max(required, EnvSecretsProtocol)
		}
	case types.Domain:
		secrets = p.PKIMount != ""
		if p.CertificateSource == "acme" {
			required = max(required, ACMEProtocol)
		}
	}
	if secrets {
		required = max(required, 1)
	}
	return required
}

// certFingerprint keys ClusterState.RevokedCerts.
func certFingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}
