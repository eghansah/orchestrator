import { useCallback, useEffect, useState } from "react";

// ── Types ─────────────────────────────────────────────────────────────────────

export interface NodeInfo {
  id: string;
  address: string;
  status: "healthy" | "draining" | "unreachable";
  cpu_cores: number;
  memory_bytes: number;
  cpu_millis_reserved: number;
  memory_bytes_reserved: number;
  disk_bytes: number;
  data_ip: string;
  last_seen_at: number; // unix seconds
  mem_total_bytes: number;
  mem_used_bytes: number;
  disk_total_bytes: number;
  disk_used_bytes: number;
}

export interface ContainerStats {
  workload_id: string;
  container_id: string;
  name: string;
  cpu_percent: number;
  mem_used_bytes: number;
  mem_limit_bytes: number;
}

export interface PortAllocation {
  container_port: number;
  allocated_port: number;
  protocol: string;
}

export interface WorkloadInfo {
  id: string;
  node_id: string;
  phase: "pending" | "scheduled" | "running" | "stopped" | "failed" | "removing";
  kind: "container" | "stack";
  name: string;
  created_at: number; // unix seconds
  port_allocations: PortAllocation[];
}

export type HeadlessSelection = "group" | "replica";

export interface HeadlessTarget {
  workload_kind: "container" | "stack";
  workload_name: string;
  workload_id?: string; // legacy ID binding of aliases saved before name binding
  selection: HeadlessSelection;
  replica_index: number;
  compose_service?: string;
  ordinal?: number;
}

export interface HeadlessEndpoint {
  ip: string;
  node_id: string;
  container: string;
  status: string;
}

export interface HeadlessResolution {
  target_label: string;
  endpoints: HeadlessEndpoint[];
  status: "available" | "unavailable";
  reason?: string;
}

export interface HeadlessService extends HeadlessResolution {
  id: string;
  name: string;
  dns_name: string;
  container_port: number;
  target: HeadlessTarget;
  created_at: number;
  updated_at: number;
}

export interface HeadlessRequest {
  name: string;
  container_port: number;
  target: HeadlessTarget;
}

export interface HeadlessWorkloadOption {
  workload_id: string;
  name: string;
  kind: "container" | "stack";
  replicas: { index: number; name: string; node_id: string; phase: string }[];
  compose_services?: string[];
}

export interface HeadlessPreview {
  resolution: HeadlessResolution;
  connection?: string;
  error?: string;
}

export interface ActualContainer {
  workload_id: string;
  container_id: string;
  name: string;
  status: string; // raw nerdctl status, e.g. "Up 2 minutes"
  started_at: number; // unix seconds, 0 if not running
  compose_project?: string; // set for stack service containers
}

export interface ActualStack {
  workload_id: string;
  name: string;
  services: ActualContainer[];
}

export interface ClusterState {
  leader_id: string;
  is_leader: boolean;
  leader_addr: string;
  nodes: NodeInfo[];
  workloads: WorkloadInfo[];
  actual_containers: ActualContainer[];
  actual_stacks: ActualStack[];
  container_stats: ContainerStats[];
  registries: Registry[];
  secrets: Secret[];
  config_values: ConfigValue[];
  trusted_cas: TrustedCA[];
}

export interface MutationResult {
  accepted: boolean;
  workload_id?: string;
  reason?: string;
  error?: string;
}

export interface MTLSReplica {
  workload_id: string;
  name: string;
  node_id: string;
  enforcement: "enforced" | "permissive" | "opted-out" | "not-enforced" | "unsupported";
  reason: string;
  cert_serial: string;
  cert_not_after: string; // unix seconds; "0" without a certificate
  renewal_error: string;
}
export interface MTLSService {
  service: string;
  inbound_opt_out: boolean;
  opt_out_effective: boolean;
  restrict_callers: boolean;
  allowed_callers: string[];
  proxy_protocol: boolean;
  updated_by: string;
  updated_at: string;
  ports: number[];
  replicas: MTLSReplica[];
}
export interface MTLSReport {
  mode: "off" | "permissive" | "strict";
  prohibit_opt_out: boolean;
  default_callers: "any" | "none";
  cert_ttl_seconds: string;
  renew_before_seconds: string;
  cas: { id: string; signing: boolean; created_at: string; not_after: string }[];
  services: MTLSService[];
  audit: { at: string; actor: string; service: string; detail: string }[];
}
export interface MTLSSettingsRequest {
  mode: string;
  prohibit_opt_out: boolean;
  default_callers: string;
  cert_ttl_seconds: number;
  renew_before_seconds: number;
}
export interface MTLSPolicyRequest {
  service: string;
  inbound_opt_out?: boolean;
  restrict_callers?: boolean;
  allowed_callers?: string[];
  proxy_protocol?: boolean;
}

export type SecretScope = "workload" | "global";

export interface SecretDeclarations {
  secrets?: { service?: string; name: string; scope?: SecretScope; target?: string; global?: string; env?: string }[];
  secret_owners?: Record<string, string>;
}

export interface StoredSecret {
  service?: string;
  name: string;
}

export interface AppSummary {
  name: string;
  state?: "detached" | "removing";
  live?: number;
  latest?: number;
  status?: string; // of the latest release
  domain?: string;
  replicas?: number;
}

export interface AppRelease {
  number: number;
  status: string;
  image: string; // pinned by digest
  error?: string;
  createdAt: number; // unix seconds
  rollbackOf?: number;
}

export interface AppDetail extends AppSummary {
  shown?: number; // the release the settings come from
  image?: string;
  tag?: string; // as written in the app file
  port?: number;
  health?: string;
  env?: Record<string, string>;
  secrets?: { name: string; global?: string; target?: string; env?: string }[];
  releases: AppRelease[]; // newest first
}

export interface DeletedItem {
  name: string;
  definition: boolean;
  deletedAt: number; // unix seconds
  purgeAt?: number;
  secrets?: string[];
}

export interface WorkloadSpec {
  id: string;
  kind: "container" | "stack";
  name: string;
  image?: string;
  command?: string[];
  env?: string[];
  ports?: { container_port: number; protocol: string }[];
  volumes?: { source: string; target: string; read_only: boolean }[];
  labels?: Record<string, string>;
  namespace?: string;
  compose_yaml?: string;
}

export interface RunRequest extends SecretDeclarations {
  cpus?: string;
  memory?: string;
  name: string;
  image: string;
  command: string[];
  env: string[];
  ports: string[];
	volumes?: Volume[];
	config_refs?: Record<string, string>;
	secret_refs?: Record<string, string>;
	restart_policy?: "always" | "on-failure" | "never";
}

export interface StackRequest extends SecretDeclarations {
  name: string;
  compose_yaml: string;
  secret_refs?: Record<string, string>;
  config_refs?: Record<string, string>;
	secret_mounts?: SecretMount[];
	config_mounts?: ConfigMount[];
}

export interface IngressRule {
  id: string;
  name: string;
  domain_id: string;
  host: string;
  path_prefix: string;
  container_fqdn: string;
  container_port: number;
  response_timeout_seconds: number; // 0 uses the default 30 seconds
  system_port: number;
  created_at: number; // unix seconds
}

export interface CreateIngressRequest {
  name?: string;
  domain_id: string;
  path_prefix: string;
  container_fqdn: string;
  container_port: number;
  response_timeout_seconds?: number;
}

export interface CronJob {
  id: string;
  name: string;
  schedule: string;
  image: string;
  command: string[];
  env: string[];
  networks: string[];
  insecure_registry: boolean;
  timeout_seconds: number;
  delivery_tag: "at_least_once" | "at_most_once";
  paused: boolean;
  created_at: number; // unix seconds
  updated_at: number; // unix seconds
  next_run_at?: number; // unix seconds; 0/absent if paused or unparseable
}

export interface CreateCronJobRequest {
  name: string;
  schedule: string;
  image: string;
  command?: string[];
  env?: string[];
  networks?: string[];
  insecure_registry?: boolean;
  timeout_seconds: number;
  delivery_tag: "at_least_once" | "at_most_once";
}

export interface CronFiring {
  id: string;
  job_id: string;
  node_id: string;
  scheduled_at: number; // unix seconds
  status: "claimed" | "running" | "succeeded" | "failed" | "lost";
  attempt: number;
  claimed_at: number; // unix seconds
  started_at: number; // unix seconds; 0 = not yet started
  finished_at: number; // unix seconds; 0 = not yet finished
  exit_code: number;
  duration_ms: number;
  output_tail: string;
  error: string;
}

export interface Service {
  id: string;
  name: string;
  container_fqdn: string;
  container_port: number;
  system_port: number;
  created_at: number; // unix seconds
}

export interface CreateServiceRequest {
  name: string;
  container_fqdn: string;
  container_port: number;
}

export interface Domain {
  id: string;
  name: string;
  tls_cert: string;
  tls_key?: string; // only present in create/regenerate responses
  csr?: string;     // PEM CSR; empty on domains created before this feature
  enabled: boolean;
  created_at: number; // unix seconds
  certificate_source?: "manual" | "openbao" | "acme";
  pki_mount?: string;
  pki_role?: string;
  cert_ttl_seconds?: number;
  cert_expires_at?: number;
  acme?: ACMEStatus;
}

export interface ACMEStatus {
  email: string;
  directory: string;
  pending: boolean;       // no certificate yet, or an issue is queued
  failures?: number;
  last_error?: string;
  last_attempt?: number;  // unix seconds
  retry_after?: number;   // unix seconds
}

export interface ACMEDomainRequest {
  enabled: boolean;
  email: string;
  staging: boolean;
  directory?: string;
  accept_tos: boolean;
}

export interface IngressTLSPolicy {
  min_version: "TLSv1.2" | "TLSv1.3";
  tls12_ciphers: string;
  tls13_ciphers: string;
  strict_sni: boolean;
  redirect_http: boolean;
  hsts_max_age: number;
}

export interface CreateDomainRequest {
  name: string;
  tls_cert?: string;
  tls_key?: string;
  certificate_source?: "manual" | "openbao" | "acme";
  pki_mount?: string;
  pki_role?: string;
  cert_ttl_seconds?: number;
  acme?: ACMEDomainRequest;
}

export interface OpenBaoDomainRequest {
  enabled: boolean;
  pki_mount: string;
  pki_role: string;
  cert_ttl_seconds: number;
}

export interface CSRSubject {
  organization?: string;
  organizational_unit?: string;
  country?: string;
  state?: string;
  locality?: string;
  email_address?: string;
}

export interface User {
  id: string;
  username: string;
  enabled: boolean;
  mfa_enabled: boolean;
  created_at: number; // unix seconds
}

export type LoginStep1Response =
  | { status: "mfa_setup"; pending_token: string; secret: string; qr_uri: string }
  | { status: "mfa_required"; pending_token: string }
  | { token: string }; // bootstrap mode

export interface CreateUserRequest {
  username: string; // AD username; no password — authentication is handled by LDAP
}

export interface SecretMount {
  service: string;
  secret_name: string;
  target?: string;
  mode?: number;
}

export interface ConfigMount {
  service: string;
  config_name: string;
  target?: string;
  mode?: number;
}

export interface Volume {
  source: string;
  target?: string;
  read_only?: boolean;
  type?: string; // "bind" | "volume" | "secret" | "config"; empty/omitted treated as "bind"
  mode?: number; // file perm bits; meaningful for secret/config
}

export interface WorkloadTemplate extends SecretDeclarations {
  id: string;
  name: string;
  description: string;
  kind: "container" | "stack";
  replicas?: number;
  compose_yaml?: string;
  image?: string;
  insecure_registry?: boolean;
  volumes?: Volume[];
  secret_refs?: Record<string, string>;
  config_refs?: Record<string, string>;
  secret_mounts?: SecretMount[];
  config_mounts?: ConfigMount[];
  created_at: number; // unix seconds
}

export interface CreateTemplateRequest extends SecretDeclarations {
  name: string;
  description?: string;
  kind: "container" | "stack";
  replicas?: number;
  compose_yaml?: string;
  image?: string;
  command?: string[];
  env?: string[];
  ports?: { container_port: number; protocol: string }[];
  volumes?: Volume[];
  labels?: Record<string, string>;
  namespace?: string;
  insecure_registry?: boolean;
  secret_refs?: Record<string, string>;
  config_refs?: Record<string, string>;
  secret_mounts?: SecretMount[];
  config_mounts?: ConfigMount[];
}

export interface Registry {
  id: string;
  name: string;
  url: string;
  username: string;
  created_at: number; // unix seconds
}

export interface CreateRegistryRequest {
  name: string;
  url: string;
  username: string;
  password: string;
}

export interface Secret {
  id: string;
  name: string;
  created_at: number; // unix seconds
}

export interface ConfigValue {
  id: string;
  name: string;
  value: string;
  created_at: number; // unix seconds
  updated_at: number; // unix seconds
}

export interface APIToken {
  id: string;
  name: string;
  role: "admin" | "readonly";
  owner: string;
  created_at: number; // unix seconds
  expires_at?: number; // unix seconds; absent = never
  current?: boolean; // the token this console session is using
}

export interface CreatedAPIToken extends APIToken {
  token: string; // the secret; returned only once
}

export interface CreateAPITokenRequest {
  name: string;
  role: "admin" | "readonly";
  expires_days: number; // 0 = never
}

export interface TrustedCA {
  id: string;
  label: string;
  pem: string;
  appliesToOpenBao: boolean;
  appliesToRegistries: boolean;
  notAfter?: number; // unix seconds
  expired: boolean;
  createdAt: number; // unix seconds
}

export interface CreateTrustedCARequest {
  label: string;
  pem: string;
  appliesToOpenBao: boolean;
  appliesToRegistries: boolean;
}

export interface UpdateTrustedCARequest {
  label: string;
  pem: string; // blank keeps the existing certificate
  appliesToOpenBao: boolean;
  appliesToRegistries: boolean;
}

export interface CreateSecretRequest {
  name: string;
  value: string;
}

export interface UpdateSecretRequest {
  value: string;
}

export interface CreateConfigValueRequest {
  name: string;
  value: string;
}

export interface UpdateConfigValueRequest {
  value: string;
}

export interface VersionInfo {
  version: string;
}

export interface ImportReport {
  imported: Record<string, number>;
  skipped?: string[];
  errors?: string[];
  notes?: string[]; // what is left for the user to do
}

export interface OpenBaoStatus {
  configured: boolean;
  address?: string;
  mount?: string;
  insecureSkipVerify: boolean;
  roleId?: string;
  authMount?: string;
  connected: boolean;
  error?: string;
  workloadSecretsReady?: boolean;
  workloadSecretsError?: string;
}

export interface SetOpenBaoConfigRequest {
  address: string;
  token: string;
  mount: string;
  insecureSkipVerify: boolean;
  roleId: string;
  secretId: string;
  authMount: string;
}

export interface BaoSealStatus {
  configured: boolean;
  reachable: boolean;
  error?: string;
  initialized: boolean;
  sealed: boolean;
  progress: number;
  threshold: number;
  shares: number;
}

export interface ContainerInspectResult {
  id: string;
  name: string;
  status: string;
  running: boolean;
  pid: number;
  started_at: string;
  image: string;
  env: string[];
  port_bindings: Record<string, { host_ip: string; host_port: string }[]>;
  networks: { name: string; interface?: string; ip_address: string; gateway: string; mac_address: string }[];
  mounts: { type: string; name: string; source: string; destination: string; mode: string; rw: boolean }[];
  last_command: string;
  compose_project: string;
}

export interface NetworkListEntry {
  network_id: string;
  name: string;
  driver: string;
  ipv4: string;
  labels: string;
}

export interface NetworkInspectResult {
  name: string;
  id: string;
  driver: string;
  subnet: string;
  gateway: string;
  containers: { name: string; ipv4_address: string }[];
  labels: Record<string, string>;
}

export interface VolumeListEntry {
  name: string;
  driver: string;
  mountpoint: string;
  labels: string;
}

export interface VolumeInspectResult {
  name: string;
  driver: string;
  mountpoint: string;
  labels: Record<string, string>;
  scope: string;
}

export interface ChangelogSection {
  title: string;
  items: string[];
}

export interface ChangelogRelease {
  version: string;
  date: string;
  summary: string;
  sections: ChangelogSection[];
}

export interface SystemServiceInfo {
  name: string;
  role: string;
  kind: "container" | "process";
  status: "running" | "stopped" | "not found" | "unknown";
  controllable: boolean;
}

export interface SystemDiagnostics {
  warnings: string[];
}

export interface NetworkTroubleshootNetwork {
  name: string;
  subnet: string;
  gateway: string;
  bridge_device: string;
  internal: boolean;
}

export interface NetworkTroubleshootOverlap {
  network: string;
  network_subnet: string;
  interface: string;
  interface_cidr: string;
}

export interface NetworkTroubleshootConnResult {
  networks: string[];
  target: string;
  success: boolean;
  latency_ms?: number;
  error?: string;
  addrs?: string[];
  routes?: string[];
  resolver?: string;
  resolved_ips?: string[];
  dns_error?: string;
  dialed?: string;
  stage?: string; // discovery | route-gateway | tunnel-or-forwarding | destination-listener | probe | connect
}

export interface MeshCheck {
  ok: boolean;
  error?: string;
  since?: string;
}

export interface MeshPeerStatus {
  public_key: string;
  endpoint?: string;
  allowed_ips?: string[];
  last_handshake?: string;
  rx_bytes: number;
  tx_bytes: number;
}

export interface MeshStatus {
  enabled: boolean;
  subnet?: string;
  gateway?: string;
  mesh_cidr?: string;
  network: MeshCheck;
  network_drift?: string[];
  pending_compose?: string[];
  needs_recreation?: string[];
  last_reconcile?: string;
  last_error?: string;
  expected_peers: number;
  configured_peers: number;
  peer_config: MeshCheck;
  udp_forward: MeshCheck;
  router?: {
    observed_at: string;
    device: string;
    listen_port: number;
    gateway: MeshCheck;
    dns: MeshCheck;
    peers: MeshPeerStatus[] | null;
    peer_error?: string;
  };
  router_stale?: boolean;
  traffic: "unknown" | "single-node" | "configured" | "verified";
}

export interface NetworkTroubleshootReport {
  generated_at: string;
  networks: NetworkTroubleshootNetwork[];
  overlaps: NetworkTroubleshootOverlap[];
  conn_tests?: NetworkTroubleshootConnResult[];
  mesh?: MeshStatus;
  proxy?: ProxyListeners; // proxyd's service listeners; absent if it never reported
  resolvers?: ResolverReport; // each managed container's effective resolver order
}

export interface ContainerResolver {
  container: string;
  nameservers: string[] | null;
  search?: string[];
  ok: boolean;
  problem?: string;
}

export interface ResolverReport {
  expected?: string; // the node's svc.local resolver
  port?: number;
  problem?: string; // why no container on this node can resolve svc.local
  containers: ContainerResolver[] | null;
}

export interface ProxyListener {
  addr: string;
  service: string;
  ready: boolean;
  backends?: string[];
  error?: string; // last bind failure while not ready
  attempts?: number;
  since: string;
}

export interface ProxyListeners {
  updated_at: string;
  pid: number;
  listeners: ProxyListener[] | null;
  stale: boolean; // proxyd has stopped refreshing the status: probably not running
  error?: string; // the status file could not be read
}

export interface NetworkTroubleshootResponse {
  report: NetworkTroubleshootReport;
  log_path: string;
}

// ── Auth token ────────────────────────────────────────────────────────────────

const TOKEN_KEY = "orchestrator_token";

let _token: string = localStorage.getItem(TOKEN_KEY) ?? "";
let _onAuthError: (() => void) | null = null;

export function setToken(t: string) {
  _token = t;
  if (t) localStorage.setItem(TOKEN_KEY, t);
  else localStorage.removeItem(TOKEN_KEY);
}

export function getToken(): string { return _token; }
export function hasToken(): boolean { return !!_token; }

/** Called by App to be notified when any API call returns 401. */
export function setAuthErrorHandler(fn: () => void) { _onAuthError = fn; }

export class AuthError extends Error {}

// ── Base path ─────────────────────────────────────────────────────────────────

// Reads the prefix injected by the Go server via <meta name="base-path">.
// Returns "" in dev mode (Vite serves index.html with an empty content value).
function getBasePath(): string {
  const meta = document.querySelector<HTMLMetaElement>('meta[name="base-path"]');
  return meta?.content?.replace(/\/$/, "") ?? "";
}

// ── REST client ───────────────────────────────────────────────────────────────

interface RequestOptions {
  body?: string;
  contentType?: string;
}

async function request<T>(method: string, path: string, jsonBody?: unknown, opts?: RequestOptions): Promise<T> {
  const headers: Record<string, string> = {};
  if (_token) headers["Authorization"] = `Bearer ${_token}`;

  let rawBody: string | undefined;
  if (opts?.body !== undefined) {
    rawBody = opts.body;
    headers["Content-Type"] = opts.contentType ?? "text/plain";
  } else if (jsonBody !== undefined) {
    rawBody = JSON.stringify(jsonBody);
    headers["Content-Type"] = "application/json";
  }

  const res = await fetch(getBasePath() + path, {
    method,
    headers,
    body: rawBody,
  });

  if (res.status === 401) {
    setToken("");
    _onAuthError?.();
    throw new AuthError("Unauthorized — token invalid or expired");
  }

  const data = await res.json();
  if (!res.ok) {
    throw new Error((data as { error?: string }).error ?? `HTTP ${res.status}`);
  }
  return data as T;
}

export const api = {
  login: async (username: string, password: string): Promise<LoginStep1Response> => {
    const res = await fetch(getBasePath() + "/api/auth/login", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ username, password }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error((data as { error?: string }).error ?? `HTTP ${res.status}`);
    return data as LoginStep1Response;
  },
  verifyMFA: async (pendingToken: string, code: string): Promise<{ token: string }> => {
    const res = await fetch(getBasePath() + "/api/auth/mfa", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ pending_token: pendingToken, code }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error((data as { error?: string }).error ?? `HTTP ${res.status}`);
    return data as { token: string };
  },
  logout: () => request<{ ok: boolean }>("POST", "/api/auth/logout"),
  getVersion: () => request<VersionInfo>("GET", "/api/version"),
  getState: () => request<ClusterState>("GET", "/api/state"),
  getWorkload: (id: string) => request<WorkloadSpec>("GET", `/api/workloads/${id}`),
  submitContainer: (req: RunRequest) =>
    request<MutationResult>("POST", "/api/workloads/run", req),
  submitStack: (req: StackRequest) =>
    request<MutationResult>("POST", "/api/workloads/stack", req),
  removeWorkload: (id: string) =>
    request<MutationResult>("POST", `/api/workloads/${id}/remove`),
  drainNode: (id: string) =>
    request<MutationResult>("POST", `/api/nodes/${id}/drain`),
  undrainNode: (id: string) =>
    request<MutationResult>("POST", `/api/nodes/${id}/undrain`),
  listIngress: () => request<IngressRule[]>("GET", "/api/ingress"),
  createIngress: (req: CreateIngressRequest) =>
    request<{ rule_id: string; system_port: number; accepted: boolean }>(
      "POST",
      "/api/ingress",
      req
    ),
  updateIngress: (id: string, req: CreateIngressRequest) =>
    request<IngressRule>("POST", `/api/ingress/${id}/update`, req),
  deleteIngress: (id: string) =>
    request<MutationResult>("POST", `/api/ingress/${id}/delete`),
  listCronJobs: () => request<CronJob[]>("GET", "/api/cron"),
  createCronJob: (req: CreateCronJobRequest) =>
    request<{ job_id: string; accepted: boolean; reason?: string }>("POST", "/api/cron", req),
  deleteCronJob: (id: string) =>
    request<MutationResult>("POST", `/api/cron/${id}/delete`),
  setCronJobPaused: (id: string, paused: boolean) =>
    request<MutationResult>("POST", `/api/cron/${id}/pause`, { paused }),
  runCronJobNow: (id: string) =>
    request<{ firing_id: string; accepted: boolean; reason?: string }>("POST", `/api/cron/${id}/run-now`),
  listCronFirings: (id: string) => request<CronFiring[]>("GET", `/api/cron/${id}/firings`),
  listServices: () => request<Service[]>("GET", "/api/services"),
  createService: (req: CreateServiceRequest) =>
    request<{ service_id: string; system_port: number; accepted: boolean; reason?: string }>(
      "POST",
      "/api/services",
      req
    ),
  updateService: (id: string, req: CreateServiceRequest) =>
    request<Service>("POST", `/api/services/${id}/update`, req),
  deleteService: (id: string) =>
    request<MutationResult>("POST", `/api/services/${id}/delete`),
  listHeadlessServices: () => request<HeadlessService[]>("GET", "/api/headless-services"),
  headlessTargets: () => request<HeadlessWorkloadOption[]>("GET", "/api/headless-services/targets"),
  previewHeadless: (req: HeadlessRequest, id?: string) =>
    request<HeadlessPreview>("POST", `/api/headless-services/preview${id ? `?id=${encodeURIComponent(id)}` : ""}`, req),
  createHeadless: (req: HeadlessRequest) =>
    request<{ id: string; name: string; dns_name: string }>("POST", "/api/headless-services", req),
  updateHeadless: (id: string, req: HeadlessRequest) =>
    request<{ id: string; name: string; dns_name: string }>("POST", `/api/headless-services/${id}/update`, req),
  deleteHeadless: (id: string) =>
    request<{ deleted: boolean }>("POST", `/api/headless-services/${id}/delete`),
  listDomains: () => request<Domain[]>("GET", "/api/domains"),
  createDomain: (req: CreateDomainRequest) =>
    request<Domain>("POST", "/api/domains", req),
  updateDomain: (id: string, req: CreateDomainRequest) =>
    request<Domain>("POST", `/api/domains/${id}/update`, req),
  toggleDomain: (id: string) =>
    request<Domain>("POST", `/api/domains/${id}/toggle`),
  deleteDomain: (id: string) =>
    request<{ accepted: boolean }>("POST", `/api/domains/${id}/delete`),
  regenerateDomainKeys: (id: string, subj?: CSRSubject) =>
    request<Domain>("POST", `/api/domains/${id}/regenerate`, subj),
  importDomainCert: (id: string, cert: string) =>
    request<Domain>("POST", `/api/domains/${id}/import-cert`, { tls_cert: cert }),
  setDomainOpenBao: (id: string, config: OpenBaoDomainRequest) =>
    request<Domain>("POST", `/api/domains/${id}/openbao`, config),
  setDomainACME: (id: string, config: ACMEDomainRequest) =>
    request<Domain>("POST", `/api/domains/${id}/acme`, config),
  renewDomainOpenBao: (id: string) =>
    request<Domain>("POST", `/api/domains/${id}/renew`, {}),
  getMTLS: (service?: string) =>
    request<MTLSReport>("GET", "/api/mtls" + (service ? `?service=${encodeURIComponent(service)}` : "")),
  setMTLSSettings: (req: Partial<MTLSSettingsRequest>) => request<MTLSReport>("POST", "/api/mtls/settings", req),
  setMTLSPolicy: (req: MTLSPolicyRequest) => request<MTLSReport>("POST", "/api/mtls/policy", req),
  rotateMTLSCA: (action: "add" | "activate" | "retire", ca_id?: string) =>
    request<MTLSReport>("POST", "/api/mtls/ca", { action, ca_id }),
  getIngressTLSPolicy: () => request<IngressTLSPolicy>("GET", "/api/ingress-tls-policy"),
  setIngressTLSPolicy: (policy: IngressTLSPolicy) =>
    request<IngressTLSPolicy>("POST", "/api/ingress-tls-policy", policy),
  listUsers: () => request<User[]>("GET", "/api/users"),
  createUser: (req: CreateUserRequest) => request<User>("POST", "/api/users", req),
  toggleUser: (id: string) => request<User>("POST", `/api/users/${id}/toggle`),
  deleteUser: (id: string) =>
    request<{ accepted: boolean }>("POST", `/api/users/${id}/delete`),
  resetUserMFA: (id: string) =>
    request<{ ok: boolean }>("POST", `/api/users/${id}/reset-mfa`),
  listRegistries: () => request<Registry[]>("GET", "/api/registries"),
  createRegistry: (req: CreateRegistryRequest) =>
    request<Registry>("POST", "/api/registries", req),
  updateRegistry: (id: string, req: CreateRegistryRequest) =>
    request<Registry>("POST", `/api/registries/${id}/update`, req),
  deleteRegistry: (id: string) =>
    request<{ accepted: boolean }>("POST", `/api/registries/${id}/delete`),
  saveAsDefinition: (workloadId: string, req: { name: string; description: string }) =>
    request<WorkloadTemplate>("POST", `/api/workloads/${workloadId}/save-definition`, req),
  listWorkloadSecrets: (workload: string) =>
    request<StoredSecret[]>("GET", `/api/workload-secrets/${encodeURIComponent(workload)}`),
  setWorkloadSecret: (req: StoredSecret & { workload: string; value: string }) =>
    request<{ accepted: boolean }>("POST", "/api/workload-secrets/set", req),
  deleteWorkloadSecret: (req: StoredSecret & { workload: string }) =>
    request<{ accepted: boolean }>("POST", "/api/workload-secrets/delete", req),
  listApps: () => request<AppSummary[]>("GET", "/api/apps"),
  getApp: (name: string) => request<AppDetail>("GET", `/api/apps/${encodeURIComponent(name)}`),
  exportApp: async (name: string, release?: number): Promise<Blob> => {
    const query = release ? `?release=${release}` : "";
    const resp = await fetch(getBasePath() + `/api/apps/${encodeURIComponent(name)}/compose${query}`, {
      headers: { Authorization: `Bearer ${_token}` },
    });
    if (!resp.ok) {
      const text = await resp.text();
      throw new Error(`HTTP ${resp.status}: ${text}`);
    }
    return resp.blob();
  },
  listDeleted: () => request<DeletedItem[]>("GET", "/api/deleted"),
  restoreDeleted: (name: string) =>
    request<{ accepted: boolean }>("POST", `/api/deleted/${encodeURIComponent(name)}/restore`),
  deleteDeleted: (name: string) =>
    request<{ purgeAt: number }>("POST", `/api/deleted/${encodeURIComponent(name)}/delete`),
  listTemplates: () => request<WorkloadTemplate[]>("GET", "/api/templates"),
  createTemplate: (req: CreateTemplateRequest) =>
    request<WorkloadTemplate>("POST", "/api/templates", req),
  updateTemplate: (id: string, req: CreateTemplateRequest) =>
    request<WorkloadTemplate>("POST", `/api/templates/${id}/update`, req),
  deleteTemplate: (id: string) =>
    request<{ accepted: boolean }>("POST", `/api/templates/${id}/delete`),
  deployTemplate: (id: string) =>
    request<{ accepted: boolean; workload_id?: string; reason?: string }>("POST", `/api/templates/${id}/deploy`),
  exportTemplate: async (id: string): Promise<Blob> => {
    const resp = await fetch(getBasePath() + `/api/templates/${id}/export`, {
      headers: { Authorization: `Bearer ${_token}` },
    });
    if (!resp.ok) {
      const text = await resp.text();
      throw new Error(`HTTP ${resp.status}: ${text}`);
    }
    return resp.blob();
  },
  importTemplate: (yamlText: string, overwrite: boolean) =>
    request<WorkloadTemplate>("POST", `/api/templates/import${overwrite ? "?overwrite=true" : ""}`, undefined, {
      body: yamlText,
      contentType: "application/yaml",
    }),
  getContainerLogs: (name: string, tail = 200) =>
    request<{ logs: string }>("GET", `/api/containers/${encodeURIComponent(name)}/logs?tail=${tail}`),
  inspectContainer: (name: string) =>
    request<ContainerInspectResult>("GET", `/api/containers/${encodeURIComponent(name)}/inspect`),
  restartContainer: (name: string) =>
    request<{ ok: boolean }>("POST", `/api/containers/${encodeURIComponent(name)}/restart`),
  getComposeFile: (stackName: string) =>
    request<{ content: string }>("GET", `/api/stacks/${encodeURIComponent(stackName)}/compose-file`),
  getRegistryCatalog: (id: string, search?: string) =>
    request<{ repos: string[] }>(
      "GET",
      `/api/registries/${id}/catalog${search ? `?search=${encodeURIComponent(search)}` : ""}`
    ),
  getRepoTags: (id: string, repo: string) =>
    request<{ tags: string[] }>(
      "GET",
      `/api/registries/${id}/tags?repo=${encodeURIComponent(repo)}`
    ),
  getImageEnv: (id: string, repo: string, tag: string) =>
    request<{ env: string[] }>(
      "GET",
      `/api/registries/${id}/env?repo=${encodeURIComponent(repo)}&tag=${encodeURIComponent(tag)}`
    ),
  listSecrets: () => request<Secret[]>("GET", "/api/secrets"),
  createSecret: (req: CreateSecretRequest) =>
    request<Secret>("POST", "/api/secrets", req),
  deleteSecret: (id: string) =>
    request<{ accepted: boolean }>("POST", `/api/secrets/${id}/delete`),
  updateSecret: (id: string, req: UpdateSecretRequest) =>
    request<Secret>("POST", `/api/secrets/${id}/update`, req),
  listConfigValues: () => request<ConfigValue[]>("GET", "/api/config-values"),
  createConfigValue: (req: CreateConfigValueRequest) =>
    request<ConfigValue>("POST", "/api/config-values", req),
  updateConfigValue: (id: string, req: UpdateConfigValueRequest) =>
    request<ConfigValue>("POST", `/api/config-values/${id}/update`, req),
  deleteConfigValue: (id: string) =>
    request<{ accepted: boolean }>("POST", `/api/config-values/${id}/delete`),
  getOpenBaoStatus: () => request<OpenBaoStatus>("GET", "/api/openbao/status"),
  setOpenBaoConfig: (req: SetOpenBaoConfigRequest) =>
    request<{ accepted: boolean }>("POST", "/api/openbao/config", req),
  getBaoSealStatus: () => request<BaoSealStatus>("GET", "/api/openbao/seal-status"),
  unsealBao: (key: string) =>
    request<BaoSealStatus>("POST", "/api/openbao/unseal", { key }),
  listTokens: () => request<APIToken[]>("GET", "/api/tokens"),
  createToken: (req: CreateAPITokenRequest) => request<CreatedAPIToken>("POST", "/api/tokens", req),
  revokeToken: (id: string) => request<{ revoked: boolean }>("POST", `/api/tokens/${id}/revoke`),
  listTrustedCAs: () => request<TrustedCA[]>("GET", "/api/trusted-cas"),
  createTrustedCA: (req: CreateTrustedCARequest) =>
    request<TrustedCA>("POST", "/api/trusted-cas", req),
  updateTrustedCA: (id: string, req: UpdateTrustedCARequest) =>
    request<TrustedCA>("POST", `/api/trusted-cas/${id}/update`, req),
  deleteTrustedCA: (id: string) =>
    request<{ accepted: boolean }>("POST", `/api/trusted-cas/${id}/delete`),
  adminCompact: () => request<{ accepted: boolean }>("POST", "/api/admin/compact"),
  listNetworks: () => request<NetworkListEntry[]>("GET", "/api/networks"),
  inspectNetwork: (name: string) =>
    request<NetworkInspectResult>("GET", `/api/networks/${encodeURIComponent(name)}/inspect`),
  listVolumes: () => request<VolumeListEntry[]>("GET", "/api/volumes"),
  inspectVolume: (name: string) =>
    request<VolumeInspectResult>("GET", `/api/volumes/${encodeURIComponent(name)}/inspect`),
  getChangelog: () => request<ChangelogRelease[]>("GET", "/api/system/changelog"),
  listSystemServices: () => request<SystemServiceInfo[]>("GET", "/api/system/services"),
  getSystemDiagnostics: () => request<SystemDiagnostics>("GET", "/api/system/diagnostics"),
  analyzeNetworks: () =>
    request<NetworkTroubleshootResponse>("GET", "/api/system/network-troubleshoot"),
  troubleshootNetwork: (target: string) =>
    request<NetworkTroubleshootResponse>("POST", "/api/system/network-troubleshoot", { target }),
  startSystemService: (name: string) =>
    request<{ ok: boolean }>("POST", `/api/system/services/${encodeURIComponent(name)}/start`),
  stopSystemService: (name: string) =>
    request<{ ok: boolean }>("POST", `/api/system/services/${encodeURIComponent(name)}/stop`),
  exportCluster: async (): Promise<Blob> => {
    const resp = await fetch(getBasePath() + "/api/export", {
      headers: { Authorization: `Bearer ${_token}` },
    });
    if (!resp.ok) {
      const text = await resp.text();
      throw new Error(`HTTP ${resp.status}: ${text}`);
    }
    return resp.blob();
  },
  importCluster: (yamlText: string, overwrite: boolean) =>
    request<ImportReport>("POST", `/api/import${overwrite ? "?overwrite=true" : ""}`, undefined, {
      body: yamlText,
      contentType: "application/yaml",
    }),
};

// ── useClusterState hook ──────────────────────────────────────────────────────

export function useClusterState(intervalMs = 5000) {
  const [state, setState] = useState<ClusterState | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);

  const refetch = useCallback(async () => {
    try {
      const data = await api.getState();
      setState(data);
      setError(null);
    } catch (e) {
      setError(String(e));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    refetch();
    const id = setInterval(refetch, intervalMs);
    return () => clearInterval(id);
  }, [refetch, intervalMs]);

  return { state, error, loading, refetch };
}

// ── Utilities ─────────────────────────────────────────────────────────────────

export function formatAge(unixSec: number): string {
  if (!unixSec) return "—";
  const secs = Math.floor(Date.now() / 1000) - unixSec;
  if (secs < 60) return `${secs}s`;
  if (secs < 3600) return `${Math.floor(secs / 60)}m${secs % 60}s`;
  if (secs < 86400)
    return `${Math.floor(secs / 3600)}h${Math.floor((secs % 3600) / 60)}m`;
  return `${Math.floor(secs / 86400)}d${Math.floor((secs % 86400) / 3600)}h`;
}
