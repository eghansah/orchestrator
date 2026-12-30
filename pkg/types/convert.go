package types

import (
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

func WorkloadToProto(w Workload) *gen.Workload {
	pw := &gen.Workload{
		Id:        w.ID,
		Phase:     gen.WorkloadPhase(w.Phase),
		NodeId:    w.NodeID,
		CreatedAt: w.CreatedAt.Unix(),
		GroupName: w.GroupName,
		SpecHash:  w.SpecHash,
		Revision:  w.Revision,
	}
	if w.Container != nil {
		pw.Spec = &gen.Workload_Container{Container: ContainerSpecToProto(*w.Container)}
	} else if w.Stack != nil {
		pw.Spec = &gen.Workload_Stack{Stack: ComposeStackSpecToProto(*w.Stack)}
		pw.ResolvedEnv = w.Stack.ResolvedEnv
	}
	for _, pa := range w.PortAllocations {
		pw.PortAllocations = append(pw.PortAllocations, &gen.PortAllocation{
			ContainerPort: pa.ContainerPort,
			AllocatedPort: pa.AllocatedPort,
			Protocol:      pa.Protocol,
		})
	}
	for _, rf := range w.ResolvedSecretFiles {
		pw.ResolvedSecretFiles = append(pw.ResolvedSecretFiles, &gen.ResolvedSecretFile{
			Name:      rf.Name,
			Target:    rf.Target,
			Mode:      rf.Mode,
			Service:   rf.Service,
			Plaintext: rf.Plaintext,
			IsConfig:  rf.IsConfig,
		})
	}
	pw.SecretFetch = secretFetchToProto(w.SecretFetch)
	pw.RegistryLogins = RegistryLoginsToProto(w.RegistryLogins)
	return pw
}

func WorkloadFromProto(pw *gen.Workload) Workload {
	w := Workload{
		ID:        pw.Id,
		Phase:     WorkloadPhase(pw.Phase),
		NodeID:    pw.NodeId,
		CreatedAt: time.Unix(pw.CreatedAt, 0),
		GroupName: pw.GroupName,
		SpecHash:  pw.SpecHash,
		Revision:  pw.Revision,
	}
	switch s := pw.Spec.(type) {
	case *gen.Workload_Container:
		spec := ContainerSpecFromProto(s.Container)
		w.Kind = KindContainer
		w.Container = &spec
	case *gen.Workload_Stack:
		spec := ComposeStackSpecFromProto(s.Stack)
		spec.ResolvedEnv = pw.ResolvedEnv
		w.Kind = KindStack
		w.Stack = &spec
	}
	for _, pa := range pw.PortAllocations {
		w.PortAllocations = append(w.PortAllocations, PortAllocation{
			ContainerPort: pa.ContainerPort,
			AllocatedPort: pa.AllocatedPort,
			Protocol:      pa.Protocol,
		})
	}
	for _, rf := range pw.ResolvedSecretFiles {
		w.ResolvedSecretFiles = append(w.ResolvedSecretFiles, ResolvedSecretFile{
			Name:      rf.Name,
			Target:    rf.Target,
			Mode:      rf.Mode,
			Service:   rf.Service,
			Plaintext: rf.Plaintext,
			IsConfig:  rf.IsConfig,
		})
	}
	w.SecretFetch = secretFetchFromProto(pw.SecretFetch)
	w.RegistryLogins = RegistryLoginsFromProto(pw.RegistryLogins)
	return w
}

func ContainerSpecToProto(s ContainerSpec) *gen.ContainerSpec {
	ports := make([]*gen.PortMapping, len(s.Ports))
	for i, p := range s.Ports {
		ports[i] = &gen.PortMapping{
			ContainerPort: p.ContainerPort,
			Protocol:      p.Protocol,
		}
	}
	vols := make([]*gen.VolumeMount, len(s.Volumes))
	for i, v := range s.Volumes {
		vols[i] = &gen.VolumeMount{Source: v.Source, Target: v.Target, ReadOnly: v.ReadOnly, Type: string(v.Type), Mode: v.Mode}
	}
	return &gen.ContainerSpec{
		Name:             s.Name,
		Image:            s.Image,
		Command:          s.Command,
		Env:              s.Env,
		Ports:            ports,
		Volumes:          vols,
		Labels:           s.Labels,
		Namespace:        s.Namespace,
		SecretRefs:       s.SecretRefs,
		ConfigRefs:       s.ConfigRefs,
		Replicas:         int32(s.Replicas),
		InsecureRegistry: s.InsecureRegistry,
		RestartPolicy:    string(s.RestartPolicy),
		Relocatable:      s.Relocatable,
		Secrets:          serviceSecretsToProto(s.Secrets),
		SecretOwners:     s.SecretOwners,
		CpuMillis:        s.CPUMillis,
		MemoryBytes:      s.MemoryBytes,
	}
}

func serviceSecretsToProto(in []ServiceSecret) []*gen.ServiceSecret {
	var out []*gen.ServiceSecret
	for _, s := range in {
		out = append(out, &gen.ServiceSecret{Service: s.Service, Name: s.Name, Scope: string(s.Scope), Target: s.Target, Global: s.Global, Env: s.Env})
	}
	return out
}

// serviceSecretsFromProto returns nil for no entries, which SpecHash relies on.
func serviceSecretsFromProto(in []*gen.ServiceSecret) []ServiceSecret {
	var out []ServiceSecret
	for _, s := range in {
		out = append(out, ServiceSecret{Service: s.Service, Name: s.Name, Scope: SecretScope(s.Scope), Target: s.Target, Global: s.Global, Env: s.Env})
	}
	return out
}

func ContainerSpecFromProto(ps *gen.ContainerSpec) ContainerSpec {
	ports := make([]PortMapping, len(ps.Ports))
	for i, p := range ps.Ports {
		ports[i] = PortMapping{ContainerPort: p.ContainerPort, Protocol: p.Protocol}
	}
	vols := make([]VolumeMount, len(ps.Volumes))
	for i, v := range ps.Volumes {
		vols[i] = VolumeMount{Source: v.Source, Target: v.Target, ReadOnly: v.ReadOnly, Type: VolumeType(v.Type), Mode: v.Mode}
	}
	return ContainerSpec{
		Name:             ps.Name,
		Image:            ps.Image,
		Command:          ps.Command,
		Env:              ps.Env,
		Ports:            ports,
		Volumes:          vols,
		Labels:           ps.Labels,
		Namespace:        ps.Namespace,
		SecretRefs:       ps.SecretRefs,
		ConfigRefs:       ps.ConfigRefs,
		Replicas:         int(ps.Replicas),
		InsecureRegistry: ps.InsecureRegistry,
		RestartPolicy:    RestartPolicy(ps.RestartPolicy),
		Relocatable:      ps.Relocatable,
		Secrets:          serviceSecretsFromProto(ps.Secrets),
		SecretOwners:     ps.SecretOwners,
		CPUMillis:        ps.CpuMillis,
		MemoryBytes:      ps.MemoryBytes,
	}
}

func ComposeStackSpecToProto(s ComposeStackSpec) *gen.ComposeStackSpec {
	mounts := make([]*gen.ComposeSecretMount, len(s.SecretMounts))
	for i, m := range s.SecretMounts {
		mounts[i] = &gen.ComposeSecretMount{Service: m.Service, SecretName: m.SecretName, Target: m.Target, Mode: m.Mode}
	}
	configMounts := make([]*gen.ComposeConfigMount, len(s.ConfigMounts))
	for i, m := range s.ConfigMounts {
		configMounts[i] = &gen.ComposeConfigMount{Service: m.Service, ConfigName: m.ConfigName, Target: m.Target, Mode: m.Mode}
	}
	return &gen.ComposeStackSpec{
		Name:             s.Name,
		ComposeYaml:      s.ComposeYAML,
		SecretRefs:       s.SecretRefs,
		ConfigRefs:       s.ConfigRefs,
		Replicas:         int32(s.Replicas),
		InsecureRegistry: s.InsecureRegistry,
		Relocatable:      s.Relocatable,
		SecretMounts:     mounts,
		ConfigMounts:     configMounts,
		Secrets:          serviceSecretsToProto(s.Secrets),
		SecretOwners:     s.SecretOwners,
	}
}

func ComposeStackSpecFromProto(ps *gen.ComposeStackSpec) ComposeStackSpec {
	mounts := make([]ComposeSecretMount, len(ps.SecretMounts))
	for i, m := range ps.SecretMounts {
		mounts[i] = ComposeSecretMount{Service: m.Service, SecretName: m.SecretName, Target: m.Target, Mode: m.Mode}
	}
	configMounts := make([]ComposeConfigMount, len(ps.ConfigMounts))
	for i, m := range ps.ConfigMounts {
		configMounts[i] = ComposeConfigMount{Service: m.Service, ConfigName: m.ConfigName, Target: m.Target, Mode: m.Mode}
	}
	return ComposeStackSpec{
		Name:             ps.Name,
		ComposeYAML:      ps.ComposeYaml,
		SecretRefs:       ps.SecretRefs,
		ConfigRefs:       ps.ConfigRefs,
		Replicas:         int(ps.Replicas),
		InsecureRegistry: ps.InsecureRegistry,
		Relocatable:      ps.Relocatable,
		SecretMounts:     mounts,
		ConfigMounts:     configMounts,
		Secrets:          serviceSecretsFromProto(ps.Secrets),
		SecretOwners:     ps.SecretOwners,
	}
}

func SecretToProto(s Secret) *gen.Secret {
	return &gen.Secret{
		Id:        s.ID,
		Name:      s.Name,
		BaoPath:   s.BaoPath,
		CreatedAt: s.CreatedAt.Unix(),
	}
}

func SecretFromProto(ps *gen.Secret) Secret {
	return Secret{
		ID:        ps.Id,
		Name:      ps.Name,
		BaoPath:   ps.BaoPath,
		CreatedAt: time.Unix(ps.CreatedAt, 0),
	}
}

func ConfigValueToProto(c ConfigValue) *gen.ConfigValue {
	return &gen.ConfigValue{
		Id:        c.ID,
		Name:      c.Name,
		Value:     c.Value,
		CreatedAt: c.CreatedAt.Unix(),
		UpdatedAt: c.UpdatedAt.Unix(),
	}
}

func ConfigValueFromProto(pc *gen.ConfigValue) ConfigValue {
	return ConfigValue{
		ID:        pc.Id,
		Name:      pc.Name,
		Value:     pc.Value,
		CreatedAt: time.Unix(pc.CreatedAt, 0),
		UpdatedAt: time.Unix(pc.UpdatedAt, 0),
	}
}

func deliveryTagToProto(d DeliveryTag) gen.DeliveryTag {
	switch d {
	case AtLeastOnce:
		return gen.DeliveryTag_AT_LEAST_ONCE
	case AtMostOnce:
		return gen.DeliveryTag_AT_MOST_ONCE
	default:
		return gen.DeliveryTag_DELIVERY_TAG_UNSPECIFIED
	}
}

func deliveryTagFromProto(d gen.DeliveryTag) DeliveryTag {
	switch d {
	case gen.DeliveryTag_AT_LEAST_ONCE:
		return AtLeastOnce
	case gen.DeliveryTag_AT_MOST_ONCE:
		return AtMostOnce
	default:
		return DeliveryUnspecified
	}
}

func firingStatusToProto(s FiringStatus) gen.FiringStatus {
	switch s {
	case FiringClaimed:
		return gen.FiringStatus_FIRING_CLAIMED
	case FiringRunning:
		return gen.FiringStatus_FIRING_RUNNING
	case FiringSucceeded:
		return gen.FiringStatus_FIRING_SUCCEEDED
	case FiringFailed:
		return gen.FiringStatus_FIRING_FAILED
	case FiringLost:
		return gen.FiringStatus_FIRING_LOST
	default:
		return gen.FiringStatus_FIRING_STATUS_UNSPECIFIED
	}
}

func firingStatusFromProto(s gen.FiringStatus) FiringStatus {
	switch s {
	case gen.FiringStatus_FIRING_CLAIMED:
		return FiringClaimed
	case gen.FiringStatus_FIRING_RUNNING:
		return FiringRunning
	case gen.FiringStatus_FIRING_SUCCEEDED:
		return FiringSucceeded
	case gen.FiringStatus_FIRING_FAILED:
		return FiringFailed
	case gen.FiringStatus_FIRING_LOST:
		return FiringLost
	default:
		return FiringStatusUnspecified
	}
}

func CronJobSpecToProto(j CronJobSpec) *gen.CronJobSpec {
	return &gen.CronJobSpec{
		Id:               j.ID,
		Name:             j.Name,
		Schedule:         j.Schedule,
		Image:            j.Image,
		Command:          j.Command,
		Env:              j.Env,
		Networks:         j.Networks,
		InsecureRegistry: j.InsecureRegistry,
		TimeoutSeconds:   int64(j.Timeout.Seconds()),
		DeliveryTag:      deliveryTagToProto(j.DeliveryTag),
		Paused:           j.Paused,
		CreatedAt:        j.CreatedAt.Unix(),
		UpdatedAt:        j.UpdatedAt.Unix(),
	}
}

func CronJobSpecFromProto(pj *gen.CronJobSpec) CronJobSpec {
	return CronJobSpec{
		ID:               pj.Id,
		Name:             pj.Name,
		Schedule:         pj.Schedule,
		Image:            pj.Image,
		Command:          pj.Command,
		Env:              pj.Env,
		Networks:         pj.Networks,
		InsecureRegistry: pj.InsecureRegistry,
		Timeout:          time.Duration(pj.TimeoutSeconds) * time.Second,
		DeliveryTag:      deliveryTagFromProto(pj.DeliveryTag),
		Paused:           pj.Paused,
		CreatedAt:        time.Unix(pj.CreatedAt, 0),
		UpdatedAt:        time.Unix(pj.UpdatedAt, 0),
	}
}

func CronFiringToProto(f CronFiring) *gen.CronFiring {
	return &gen.CronFiring{
		Id:          f.ID,
		JobId:       f.JobID,
		NodeId:      f.NodeID,
		ScheduledAt: f.ScheduledAt.Unix(),
		Status:      firingStatusToProto(f.Status),
		Attempt:     int32(f.Attempt),
		ClaimedAt:   f.ClaimedAt.Unix(),
		StartedAt:   unixOrZero(f.StartedAt),
		FinishedAt:  unixOrZero(f.FinishedAt),
		ExitCode:    f.ExitCode,
		DurationMs:  f.DurationMS,
		OutputTail:  f.OutputTail,
		Error:       f.Error,
	}
}

func CronFiringFromProto(pf *gen.CronFiring) CronFiring {
	return CronFiring{
		ID:          pf.Id,
		JobID:       pf.JobId,
		NodeID:      pf.NodeId,
		ScheduledAt: time.Unix(pf.ScheduledAt, 0),
		Status:      firingStatusFromProto(pf.Status),
		Attempt:     int(pf.Attempt),
		ClaimedAt:   time.Unix(pf.ClaimedAt, 0),
		StartedAt:   zeroOrUnix(pf.StartedAt),
		FinishedAt:  zeroOrUnix(pf.FinishedAt),
		ExitCode:    pf.ExitCode,
		DurationMS:  pf.DurationMs,
		OutputTail:  pf.OutputTail,
		Error:       pf.Error,
	}
}

// unixOrZero/zeroOrUnix round-trip a time.Time that may legitimately be the
// zero value (StartedAt/FinishedAt before a firing reaches that stage)
// through an int64 without turning the zero value into 1970-01-01 in proto
// form, since 0 is reserved to mean "not set yet" for these two fields.
func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func zeroOrUnix(sec int64) time.Time {
	if sec == 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}

func OpenBaoConfigToProto(c OpenBaoConfig) *gen.OpenBaoConfig {
	return &gen.OpenBaoConfig{
		Address:            c.Address,
		Token:              c.Token,
		Mount:              c.Mount,
		InsecureSkipVerify: c.InsecureSkipVerify,
		RoleId:             c.RoleID,
		SecretId:           c.SecretID,
		AuthMount:          c.AuthMount,
	}
}

func OpenBaoConfigFromProto(p *gen.OpenBaoConfig) OpenBaoConfig {
	if p == nil {
		return OpenBaoConfig{}
	}
	return OpenBaoConfig{
		Address:            p.Address,
		Token:              p.Token,
		Mount:              p.Mount,
		InsecureSkipVerify: p.InsecureSkipVerify,
		RoleID:             p.RoleId,
		SecretID:           p.SecretId,
		AuthMount:          p.AuthMount,
	}
}

func NodeToProto(n Node) *gen.Node {
	return &gen.Node{
		NodeId:  n.ID,
		Address: n.Address,
		Status:  gen.NodeStatus(n.Status),
		Resources: &gen.NodeResources{
			CpuCores:    n.Resources.CPUCores,
			MemoryBytes: n.Resources.MemoryBytes,
			DiskBytes:   n.Resources.DiskBytes,
		},
		LastSeenAt:   n.LastSeenAt.Unix(),
		TlsCert:      n.TLSCert,
		DataIp:       n.DataIP,
		MeshPubKey:   n.MeshPubKey,
		MeshEndpoint: n.MeshEndpoint,
		MeshSubnet:   n.MeshSubnet,
		MeshAddr:     n.MeshAddr,

		ProtocolVersion: n.ProtocolVersion,
	}
}

func NodeFromProto(pn *gen.Node) Node {
	n := Node{
		ID:           pn.NodeId,
		Address:      pn.Address,
		Status:       NodeStatus(pn.Status),
		LastSeenAt:   time.Unix(pn.LastSeenAt, 0),
		TLSCert:      pn.TlsCert,
		DataIP:       pn.DataIp,
		MeshPubKey:   pn.MeshPubKey,
		MeshEndpoint: pn.MeshEndpoint,
		MeshSubnet:   pn.MeshSubnet,
		MeshAddr:     pn.MeshAddr,

		ProtocolVersion: pn.ProtocolVersion,
	}
	if pn.Resources != nil {
		n.Resources = NodeResources{
			CPUCores:    pn.Resources.CpuCores,
			MemoryBytes: pn.Resources.MemoryBytes,
			DiskBytes:   pn.Resources.DiskBytes,
		}
	}
	return n
}

func ServiceToProto(s Service) *gen.Service {
	return &gen.Service{
		Id:            s.ID,
		Name:          s.Name,
		ContainerFqdn: s.ContainerFQDN,
		ContainerPort: s.ContainerPort,
		SystemPort:    s.SystemPort,
		CreatedAt:     s.CreatedAt.Unix(),
	}
}

func ServiceFromProto(ps *gen.Service) Service {
	return Service{
		ID:            ps.Id,
		Name:          ps.Name,
		ContainerFQDN: ps.ContainerFqdn,
		ContainerPort: ps.ContainerPort,
		SystemPort:    ps.SystemPort,
		CreatedAt:     time.Unix(ps.CreatedAt, 0),
	}
}

func IngressRuleToProto(r IngressRule) *gen.IngressRule {
	return &gen.IngressRule{
		Id:                     r.ID,
		Name:                   r.Name,
		Host:                   r.Host,
		PathPrefix:             r.PathPrefix,
		StripPrefix:            r.StripPrefix,
		ContainerFqdn:          r.ContainerFQDN,
		ContainerPort:          r.ContainerPort,
		ResponseTimeoutSeconds: r.ResponseTimeoutSeconds,
		SystemPort:             r.SystemPort,
		CreatedAt:              r.CreatedAt.Unix(),
	}
}

func IngressRuleFromProto(pr *gen.IngressRule) IngressRule {
	return IngressRule{
		ID:                     pr.Id,
		Name:                   pr.Name,
		Host:                   pr.Host,
		PathPrefix:             pr.PathPrefix,
		StripPrefix:            pr.StripPrefix,
		ContainerFQDN:          pr.ContainerFqdn,
		ContainerPort:          pr.ContainerPort,
		ResponseTimeoutSeconds: pr.ResponseTimeoutSeconds,
		SystemPort:             pr.SystemPort,
		CreatedAt:              time.Unix(pr.CreatedAt, 0),
	}
}

func actualContainerToProto(c ActualContainer) *gen.ActualContainer {
	return &gen.ActualContainer{
		WorkloadId:     c.WorkloadID,
		ContainerId:    c.ContainerID,
		Name:           c.Name,
		Status:         c.Status,
		StartedAt:      c.StartedAt.Unix(),
		MeshIp:         c.MeshIP,
		ComposeProject: c.ComposeProject,
		ComposeService: c.ComposeService,
		ComposeNumber:  int32(c.ComposeNumber),
		State:          c.State,
		ExitCode:       int32(c.ExitCode),
		Release:        c.Release,
		Health:         c.Health,
		HealthDetail:   c.HealthDetail,
		Mtls:           replicaMTLSToProto(c.MTLS),
		Replace:        c.Replace,
	}
}

func actualContainerFromProto(c *gen.ActualContainer) ActualContainer {
	return ActualContainer{
		WorkloadID:     c.WorkloadId,
		ContainerID:    c.ContainerId,
		Name:           c.Name,
		Status:         c.Status,
		StartedAt:      time.Unix(c.StartedAt, 0),
		MeshIP:         c.MeshIp,
		ComposeProject: c.ComposeProject,
		ComposeService: c.ComposeService,
		ComposeNumber:  int(c.ComposeNumber),
		State:          c.State,
		ExitCode:       int(c.ExitCode),
		Release:        c.Release,
		Health:         c.Health,
		HealthDetail:   c.HealthDetail,
		MTLS:           replicaMTLSFromProto(c.Mtls),
		Replace:        c.Replace,
	}
}

func replicaMTLSToProto(m *ReplicaMTLS) *gen.ReplicaMTLS {
	if m == nil {
		return nil
	}
	out := &gen.ReplicaMTLS{
		ProxyRunning: m.ProxyRunning, Isolated: m.Isolated, RequiresTls: m.RequiresTLS,
		Applied: m.Applied, Wanted: m.Wanted, CertSerial: m.CertSerial,
		RenewalError: m.RenewalError, Error: m.Error, ProxyIp: m.ProxyIP,
	}
	if !m.CertNotAfter.IsZero() {
		out.CertNotAfter = m.CertNotAfter.Unix()
	}
	return out
}

func replicaMTLSFromProto(m *gen.ReplicaMTLS) *ReplicaMTLS {
	if m == nil {
		return nil
	}
	out := &ReplicaMTLS{
		ProxyRunning: m.ProxyRunning, Isolated: m.Isolated, RequiresTLS: m.RequiresTls,
		Applied: m.Applied, Wanted: m.Wanted, CertSerial: m.CertSerial,
		RenewalError: m.RenewalError, Error: m.Error, ProxyIP: m.ProxyIp,
	}
	if m.CertNotAfter != 0 {
		out.CertNotAfter = time.Unix(m.CertNotAfter, 0)
	}
	return out
}

func ActualWorkloadStateToProto(s ActualWorkloadState) *gen.ActualWorkloadState {
	containers := make([]*gen.ActualContainer, len(s.Containers))
	for i, c := range s.Containers {
		containers[i] = actualContainerToProto(c)
	}
	stacks := make([]*gen.ActualStack, len(s.Stacks))
	for i, st := range s.Stacks {
		svcs := make([]*gen.ActualContainer, len(st.Services))
		for j, svc := range st.Services {
			svcs[j] = actualContainerToProto(svc)
		}
		stacks[i] = &gen.ActualStack{WorkloadId: st.WorkloadID, Name: st.Name, Services: svcs}
	}
	return &gen.ActualWorkloadState{
		NodeId:     s.NodeID,
		Containers: containers,
		Stacks:     stacks,
		Problems:   s.Problems,
		ReportedAt: s.ReportedAt.Unix(),
	}
}

func ActualWorkloadStateFromProto(ps *gen.ActualWorkloadState) ActualWorkloadState {
	containers := make([]ActualContainer, len(ps.Containers))
	for i, c := range ps.Containers {
		containers[i] = actualContainerFromProto(c)
	}
	stacks := make([]ActualStack, len(ps.Stacks))
	for i, st := range ps.Stacks {
		svcs := make([]ActualContainer, len(st.Services))
		for j, svc := range st.Services {
			svcs[j] = actualContainerFromProto(svc)
		}
		stacks[i] = ActualStack{WorkloadID: st.WorkloadId, Name: st.Name, Services: svcs}
	}
	return ActualWorkloadState{
		NodeID:     ps.NodeId,
		Containers: containers,
		Stacks:     stacks,
		Problems:   ps.Problems,
		ReportedAt: time.Unix(ps.ReportedAt, 0),
	}
}

func secretFetchToProto(f *SecretFetch) *gen.SecretFetch {
	if f == nil {
		return nil
	}
	out := &gen.SecretFetch{Address: f.Address, CaBundle: f.CABundle, KvMount: f.KVMount}
	for _, l := range f.Logins {
		out.Logins = append(out.Logins, &gen.SecretLogin{Service: l.Service, Identity: l.Identity, RoleId: l.RoleID, WrapToken: l.WrapToken, Require: l.Require})
	}
	return out
}

func secretFetchFromProto(f *gen.SecretFetch) *SecretFetch {
	if f == nil {
		return nil
	}
	out := &SecretFetch{Address: f.Address, CABundle: f.CaBundle, KVMount: f.KvMount}
	for _, l := range f.Logins {
		out.Logins = append(out.Logins, SecretLogin{Service: l.Service, Identity: l.Identity, RoleID: l.RoleId, WrapToken: l.WrapToken, Require: l.Require})
	}
	return out
}
