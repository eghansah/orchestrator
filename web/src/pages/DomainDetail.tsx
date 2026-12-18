import { useCallback, useEffect, useState } from "react";
import {
  Alert,
  Checkbox,
  Badge,
  Box,
  Button,
  Container,
  ContentLayout,
  Flashbar,
  FlashbarProps,
  Form,
  FormField,
  Header,
  Input,
  Modal,
  SpaceBetween,
  Textarea,
} from "@cloudscape-design/components";
import Table from "../components/SortedTable";
import { api, Domain, IngressRule, CreateDomainRequest, CSRSubject, OpenBaoDomainRequest, ACMEDomainRequest } from "../api";
import { formatAge } from "../api";

type ModalMode = "edit" | "credentials" | "import" | "add-route" | "delete-confirm" | "regen-csr" | "openbao" | "acme";

interface Props {
  domainId: string;
  onNavigate: (page: string) => void;
}

function certPreview(cert: string): string {
  if (!cert) return "—";
  const lines = cert.trim().split("\n");
  return lines[0] + (lines.length > 1 ? " …" : "");
}

function downloadCSR(domain: Domain) {
  if (!domain.csr) return;
  const blob = new Blob([domain.csr], { type: "application/x-pem-file" });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = `${domain.name}.csr.pem`;
  a.click();
  URL.revokeObjectURL(url);
}

export default function DomainDetail({ domainId, onNavigate }: Props) {
  const [domain, setDomain] = useState<Domain | null>(null);
  const [rules, setRules] = useState<IngressRule[]>([]);
  const [loading, setLoading] = useState(true);
  const [flash, setFlash] = useState<FlashbarProps.MessageDefinition[]>([]);
  const [mode, setMode] = useState<ModalMode | null>(null);
  const [generated, setGenerated] = useState<Domain | null>(null);
  const [editForm, setEditForm] = useState<CreateDomainRequest>({ name: "", tls_cert: "", tls_key: "" });
  const [importCert, setImportCert] = useState("");
  const [routePathPrefix, setRoutePathPrefix] = useState("");
  const [routeContainerFQDN, setRouteContainerFQDN] = useState("");
  const [routeContainerPort, setRouteContainerPort] = useState("");
  const [csrForm, setCsrForm] = useState<CSRSubject>({});
  const [baoForm, setBaoForm] = useState<OpenBaoDomainRequest>({ enabled: true, pki_mount: "pki", pki_role: "", cert_ttl_seconds: 2592000 });
  const [acmeForm, setAcmeForm] = useState<ACMEDomainRequest>({ enabled: true, email: "", staging: false, accept_tos: false });
  const [certBusy, setCertBusy] = useState(false);

  function addFlash(type: FlashbarProps.Type, msg: string) {
    const id = String(Date.now());
    setFlash((f) => [
      ...f,
      { type, content: msg, id, dismissible: true, onDismiss: () => setFlash((f) => f.filter((x) => x.id !== id)) },
    ]);
  }

  const load = useCallback(async () => {
    try {
      const [allDomains, allRules] = await Promise.all([
        api.listDomains(),
        api.listIngress(),
      ]);
      const d = (allDomains ?? []).find((x) => x.id === domainId) ?? null;
      setDomain(d);
      setRules((allRules ?? []).filter((r) => r.domain_id === domainId));
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setLoading(false);
    }
  }, [domainId]);

  useEffect(() => { load(); }, [load]);

  // While a Let's Encrypt certificate is being issued, follow it.
  const acmePending = domain?.certificate_source === "acme" && !!domain.acme?.pending;
  useEffect(() => {
    if (!acmePending) return;
    const t = setInterval(load, 5000);
    return () => clearInterval(t);
  }, [acmePending, load]);

  function closeModal() {
    setMode(null);
    setGenerated(null);
    setImportCert("");
    setRoutePathPrefix("");
    setRouteContainerFQDN("");
    setRouteContainerPort("");
    setCsrForm({});
  }

  function openEdit() {
    if (!domain) return;
    setEditForm({ name: domain.name, tls_cert: domain.tls_cert, tls_key: "" });
    setMode("edit");
  }

  async function handleUpdate() {
    if (!domain) return;
    try {
      const resp = await api.updateDomain(domain.id, editForm);
      const userProvidedCert = !!(editForm.tls_cert && editForm.tls_key);
      const certChanged = resp.tls_cert !== domain.tls_cert;
      if (domain.certificate_source !== "openbao" && !userProvidedCert && certChanged) {
        setGenerated(resp);
        setMode("credentials");
      } else {
        addFlash("success", `Domain ${resp.name} updated`);
        closeModal();
      }
      load();
    } catch (e) {
      addFlash("error", String(e));
    }
  }

  async function handleToggle() {
    if (!domain) return;
    try {
      const resp = await api.toggleDomain(domain.id);
      setDomain(resp);
      addFlash("success", `${resp.name} ${resp.enabled ? "enabled" : "disabled"}`);
    } catch (e) {
      addFlash("error", String(e));
    }
  }

  async function handleDelete() {
    if (!domain) return;
    try {
      await api.deleteDomain(domain.id);
      onNavigate("domains");
    } catch (e) {
      addFlash("error", String(e));
      closeModal();
    }
  }

  function openRegenModal() {
    setCsrForm({});
    setMode("regen-csr");
  }

  function openBaoModal() {
    if (!domain) return;
    setBaoForm({ enabled: true, pki_mount: domain.pki_mount || "pki", pki_role: domain.pki_role || "", cert_ttl_seconds: domain.cert_ttl_seconds || 2592000 });
    setMode("openbao");
  }

  function openAcmeModal() {
    if (!domain) return;
    setAcmeForm({ enabled: true, email: domain.acme?.email ?? "", staging: (domain.acme?.directory ?? "").includes("staging"), accept_tos: false });
    setMode("acme");
  }

  async function handleSetAcme(enabled: boolean) {
    if (!domain) return;
    setCertBusy(true);
    try {
      await api.setDomainACME(domain.id, { ...acmeForm, enabled });
      addFlash("success", enabled ? "Certificate requested; the leader issues it within a minute" : "Automatic renewal disabled; current certificate retained");
      closeModal();
      load();
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setCertBusy(false);
    }
  }

  async function handleSetOpenBao(enabled: boolean) {
    if (!domain) return;
    setCertBusy(true);
    try {
      await api.setDomainOpenBao(domain.id, { ...baoForm, enabled });
      addFlash("success", enabled ? "OpenBao certificate issued; automatic renewal enabled" : "Automatic renewal disabled; current certificate retained");
      closeModal();
      load();
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setCertBusy(false);
    }
  }

  async function handleRenewNow() {
    if (!domain) return;
    setCertBusy(true);
    try {
      await api.renewDomainOpenBao(domain.id);
      addFlash("success", domain.certificate_source === "acme" ? "Renewal requested; the leader issues it within a minute" : "New certificate issued and queued for ingress deployment");
      load();
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setCertBusy(false);
    }
  }

  async function handleRegenerateKeys() {
    if (!domain) return;
    try {
      const resp = await api.regenerateDomainKeys(domain.id, csrForm);
      setGenerated(resp);
      setMode("credentials");
      load();
    } catch (e) {
      addFlash("error", String(e));
    }
  }

  async function handleImportCert() {
    if (!domain || !importCert.trim()) {
      addFlash("error", "Certificate is required");
      return;
    }
    try {
      await api.importDomainCert(domain.id, importCert.trim());
      addFlash("success", `Certificate updated for ${domain.name}`);
      closeModal();
      load();
    } catch (e) {
      addFlash("error", String(e));
    }
  }

  async function handleAddRoute() {
    const port = parseInt(routeContainerPort, 10);
    if (!domain || !routeContainerFQDN) {
      addFlash("error", "Container FQDN is required");
      return;
    }
    if (isNaN(port) || port <= 0) {
      addFlash("error", "A valid container port is required");
      return;
    }
    try {
      await api.createIngress({
        domain_id: domain.id,
        path_prefix: routePathPrefix.trim() || "/",
        container_fqdn: routeContainerFQDN,
        container_port: port,
      });
      addFlash("success", "Route added");
      closeModal();
      load();
    } catch (e) {
      addFlash("error", String(e));
    }
  }

  async function handleRemoveRoute(ruleId: string) {
    try {
      await api.deleteIngress(ruleId);
      load();
    } catch (e) {
      addFlash("error", String(e));
    }
  }


  const modalTitle =
    mode === "credentials" ? "Credentials generated" :
    mode === "import" ? "Import signed certificate" :
    mode === "edit" ? `Edit — ${domain?.name}` :
    mode === "add-route" ? "Add route" :
    mode === "delete-confirm" ? "Delete domain" :
    mode === "regen-csr" ? "Regenerate keys — CSR details" :
    mode === "openbao" ? "OpenBao certificate management" :
    mode === "acme" ? "Let's Encrypt certificate" :
    "";

  return (
    <ContentLayout
      notifications={<Flashbar items={flash} />}
      header={
        <Header
          variant="h1"
          description={domain ? `Created ${formatAge(domain.created_at)} ago` : ""}
          actions={
            <SpaceBetween direction="horizontal" size="xs">
              <Button iconName="refresh" onClick={load}>Refresh</Button>
              <Button variant="link" iconName="angle-left" onClick={() => onNavigate("domains")}>
                Domains
              </Button>
            </SpaceBetween>
          }
        >
          {loading ? domainId : (domain?.name ?? domainId)}
          {domain && (
            <>
              {" "}
              {domain.enabled
                ? <Badge color="green">Enabled</Badge>
                : <Badge color="grey">Disabled</Badge>}
            </>
          )}
        </Header>
      }
    >
      {loading ? (
        <Box>Loading…</Box>
      ) : !domain ? (
        <Box>Domain not found.</Box>
      ) : (
        <SpaceBetween size="l">

          {/* ── Identity ──────────────────────────────────────────────── */}
          <Container
            header={
              <Header
                variant="h2"
                actions={
                  <SpaceBetween direction="horizontal" size="xs">
                    <Button onClick={openEdit}>Edit</Button>
                    <Button onClick={handleToggle}>
                      {domain.enabled ? "Disable" : "Enable"}
                    </Button>
                  </SpaceBetween>
                }
              >
                Domain
              </Header>
            }
          >
            <SpaceBetween size="s">
              <div>
                <Box variant="awsui-key-label">Hostname</Box>
                <Box>{domain.name}</Box>
              </div>
              <div>
                <Box variant="awsui-key-label">Status</Box>
                <Box>
                  {domain.enabled
                    ? <Badge color="green">Enabled</Badge>
                    : <Badge color="grey">Disabled</Badge>}
                </Box>
              </div>
            </SpaceBetween>
          </Container>

          {/* ── Certificate ───────────────────────────────────────────── */}
          <Container
            header={
              <Header
                variant="h2"
                actions={
                  <SpaceBetween direction="horizontal" size="xs">
                    <Button
                      disabled={!domain.csr || (domain.certificate_source === "openbao" || domain.certificate_source === "acme")}
                      onClick={() => downloadCSR(domain)}
                    >
                      Download CSR
                    </Button>
                    <Button
                      disabled={!domain.csr || (domain.certificate_source === "openbao" || domain.certificate_source === "acme")}
                      onClick={() => setMode("import")}
                    >
                      Import signed cert
                    </Button>
                    <Button disabled={(domain.certificate_source === "openbao" || domain.certificate_source === "acme")} onClick={openRegenModal}>Regenerate keys</Button>
                    <Button onClick={openBaoModal}>OpenBao</Button>
                    <Button onClick={openAcmeModal}>Let's Encrypt</Button>
                    {(domain.certificate_source === "openbao" || domain.certificate_source === "acme") && <Button loading={certBusy} onClick={handleRenewNow}>Renew now</Button>}
                  </SpaceBetween>
                }
              >
                Certificate
              </Header>
            }
          >
            <SpaceBetween size="s">
              <div>
                <Box variant="awsui-key-label">Certificate</Box>
                <Box variant="code">{certPreview(domain.tls_cert)}</Box>
              </div>
              <div>
                <Box variant="awsui-key-label">Source</Box>
                <Box>{domain.certificate_source === "openbao" ? "OpenBao managed" : domain.certificate_source === "acme" ? "Let's Encrypt (ACME)" : "Manual / self-signed"}</Box>
              </div>
              {domain.certificate_source === "acme" && domain.acme && (
                <div>
                  <Box variant="awsui-key-label">Issuance</Box>
                  {domain.acme.last_error ? (
                    <Alert type="error">
                      Last attempt failed ({domain.acme.failures ?? 0} in a row): {domain.acme.last_error}
                      {!!domain.acme.retry_after && ` — next try ${new Date(domain.acme.retry_after * 1000).toLocaleTimeString()}`}
                    </Alert>
                  ) : (
                    <Box>{domain.acme.pending ? "Waiting for the leader to issue the certificate…" : "Issued; renewed automatically 30 days before it expires"}</Box>
                  )}
                </div>
              )}
              {!!domain.cert_expires_at && (
                <div>
                  <Box variant="awsui-key-label">Expires</Box>
                  <Box>{new Date(domain.cert_expires_at * 1000).toLocaleString()}</Box>
                </div>
              )}
              {domain.csr && (
                <div>
                  <Box variant="awsui-key-label">CSR</Box>
                  <Box variant="code">{certPreview(domain.csr)}</Box>
                </div>
              )}
            </SpaceBetween>
          </Container>

          {/* ── Routes ────────────────────────────────────────────────── */}
          <Table
            header={
              <Header
                variant="h2"
                description="HTTP/S routes that use this domain's certificate. Each route maps a path prefix to a service."
                actions={
                  <Button
                    variant="primary"
                    onClick={() => setMode("add-route")}
                  >
                    Add route
                  </Button>
                }
              >
                Routes
              </Header>
            }
            columnDefinitions={[
              { id: "path", header: "Path prefix", cell: (r) => r.path_prefix || "/" },
              { id: "container", header: "Container", cell: (r) => `${r.container_fqdn}:${r.container_port}` },
              { id: "system_port", header: "System port", cell: (r) => r.system_port },
              {
                id: "actions",
                header: "",
                cell: (r) => (
                  <Button variant="inline-link" onClick={() => handleRemoveRoute(r.id)}>
                    Remove
                  </Button>
                ),
              },
            ]}
            items={rules}
            getName={(r) => r.path_prefix || "/"}
            empty="No routes — click Add route to connect a container to this domain."
          />

          {/* ── Danger zone ───────────────────────────────────────────── */}
          <Container header={<Header variant="h2">Danger zone</Header>}>
            <Button
              variant="normal"
              onClick={() => setMode("delete-confirm")}
            >
              Delete domain
            </Button>
          </Container>

        </SpaceBetween>
      )}

      {/* ── Modals ────────────────────────────────────────────────────── */}
      <Modal
        visible={mode !== null}
        onDismiss={closeModal}
        header={modalTitle}
        footer={
          mode === "credentials" ? (
            <Button
              variant="primary"
              onClick={() => {
                addFlash("success", `Domain ${generated?.name} updated`);
                closeModal();
              }}
            >
              Done
            </Button>
          ) : mode === "delete-confirm" ? (
            <SpaceBetween direction="horizontal" size="xs">
              <Button variant="link" onClick={closeModal}>Cancel</Button>
              <Button variant="primary" onClick={handleDelete}>Delete</Button>
            </SpaceBetween>
          ) : mode === "acme" ? (
            <SpaceBetween direction="horizontal" size="xs">
              <Button variant="link" onClick={closeModal}>Cancel</Button>
              {domain?.certificate_source === "acme" && <Button loading={certBusy} onClick={() => handleSetAcme(false)}>Stop auto renewal</Button>}
              <Button variant="primary" loading={certBusy} onClick={() => handleSetAcme(true)}>Request certificate</Button>
            </SpaceBetween>
          ) : mode === "openbao" ? (
            <SpaceBetween direction="horizontal" size="xs">
              <Button variant="link" onClick={closeModal}>Cancel</Button>
              {domain?.certificate_source === "openbao" && <Button loading={certBusy} onClick={() => handleSetOpenBao(false)}>Stop auto renewal</Button>}
              <Button variant="primary" loading={certBusy} onClick={() => handleSetOpenBao(true)}>Issue and enable</Button>
            </SpaceBetween>
          ) : (
            <SpaceBetween direction="horizontal" size="xs">
              <Button variant="link" onClick={closeModal}>Cancel</Button>
              <Button
                variant="primary"
                onClick={
                  mode === "import" ? handleImportCert :
                  mode === "add-route" ? handleAddRoute :
                  mode === "regen-csr" ? handleRegenerateKeys :
                  handleUpdate
                }
              >
                {mode === "import" ? "Import" :
                 mode === "add-route" ? "Add" :
                 mode === "regen-csr" ? "Generate" :
                 "Save"}
              </Button>
            </SpaceBetween>
          )
        }
      >
        {mode === "credentials" && (
          <SpaceBetween size="m">
            <Alert type="warning">
              A self-signed certificate was generated for <strong>{generated?.name}</strong>.
              Copy and save the private key now — it will not be shown again after you close this dialog.
            </Alert>
            <FormField label="TLS Certificate (PEM)">
              <Textarea readOnly value={generated?.tls_cert ?? ""} rows={8} />
            </FormField>
            <FormField label="TLS Private Key (PEM)">
              <Textarea readOnly value={generated?.tls_key ?? ""} rows={8} />
            </FormField>
            {generated?.csr && (
              <FormField
                label="Certificate Signing Request (PEM)"
                description="Submit this to your CA to get a signed certificate."
              >
                <Textarea readOnly value={generated.csr} rows={8} />
              </FormField>
            )}
            {generated?.csr && (
              <Button iconName="download" onClick={() => generated && downloadCSR(generated)}>
                Download CSR
              </Button>
            )}
          </SpaceBetween>
        )}

        {mode === "import" && (
          <Form>
            <SpaceBetween size="m">
              <Alert type="info">
                Paste the CA-signed certificate below. The existing private key and CSR will not change.
              </Alert>
              <FormField label="Signed Certificate (PEM)" constraintText="Required">
                <Textarea
                  value={importCert}
                  onChange={(e) => setImportCert(e.detail.value)}
                  placeholder="-----BEGIN CERTIFICATE-----"
                  rows={10}
                />
              </FormField>
            </SpaceBetween>
          </Form>
        )}

        {mode === "acme" && (
          <Form>
            <SpaceBetween size="m">
              <Alert type="info">
                The leader requests a certificate for {domain?.name} from Let's Encrypt using the HTTP-01 challenge, then renews it 30 days before expiry. The name must point at this cluster and reach ingressd on port 80. The current certificate stays in place until the new one arrives, and after a failed attempt.
              </Alert>
              <FormField label="Account email" description="The CA sends expiry and problem notices here.">
                <Input value={acmeForm.email} onChange={(e) => setAcmeForm((f) => ({ ...f, email: e.detail.value }))} placeholder="ops@example.com" />
              </FormField>
              <Checkbox checked={acmeForm.staging} onChange={(e) => setAcmeForm((f) => ({ ...f, staging: e.detail.checked }))}>
                Use Let's Encrypt staging (certificates are not trusted by browsers; use it to test)
              </Checkbox>
              <Checkbox checked={acmeForm.accept_tos} onChange={(e) => setAcmeForm((f) => ({ ...f, accept_tos: e.detail.checked }))}>
                I accept the CA's terms of service
              </Checkbox>
            </SpaceBetween>
          </Form>
        )}

        {mode === "openbao" && (
          <Form>
            <SpaceBetween size="m">
              <Alert type="info">OpenBao signs a new local key and CSR now, then renews the certificate before expiry. The current certificate stays in place if signing fails. Configure the OpenBao connection on the Secrets page first.</Alert>
              <FormField label="PKI mount" description="Separate from the KV mount used for Secrets.">
                <Input value={baoForm.pki_mount} onChange={(e) => setBaoForm((f) => ({ ...f, pki_mount: e.detail.value }))} placeholder="pki" />
              </FormField>
              <FormField label="Signing role" description={`The role must permit ${domain?.name}.`}>
                <Input value={baoForm.pki_role} onChange={(e) => setBaoForm((f) => ({ ...f, pki_role: e.detail.value }))} placeholder="ingress-domains" />
              </FormField>
              <FormField label="Requested certificate lifetime (days)" description="OpenBao may apply a shorter role limit. Allowed: 1 hour to 90 days.">
                <Input type="number" value={String(baoForm.cert_ttl_seconds / 86400)} onChange={(e) => setBaoForm((f) => ({ ...f, cert_ttl_seconds: Math.round(Number(e.detail.value) * 86400) }))} />
              </FormField>
            </SpaceBetween>
          </Form>
        )}

        {mode === "edit" && (
          <Form>
            <SpaceBetween size="m">
              <FormField label="Domain name" description="Hostname matched by SNI, e.g. api.example.com">
                <Input
                  value={editForm.name ?? ""}
                  onChange={(e) => setEditForm((f) => ({ ...f, name: e.detail.value }))}
                  placeholder="api.example.com"
                />
              </FormField>
              {domain?.certificate_source !== "openbao" && (
                <>
                  <FormField
                    label="TLS Certificate (PEM)"
                    description="Leave both cert and key empty to regenerate a self-signed certificate"
                  >
                    <Textarea
                      value={editForm.tls_cert ?? ""}
                      onChange={(e) => setEditForm((f) => ({ ...f, tls_cert: e.detail.value }))}
                      placeholder="-----BEGIN CERTIFICATE-----"
                      rows={6}
                    />
                  </FormField>
                  <FormField
                    label="TLS Private Key (PEM)"
                    description="Private key is never returned by the server. Leave empty to keep the existing key, or provide a new key together with a matching certificate."
                  >
                    <Textarea
                      value={editForm.tls_key ?? ""}
                      onChange={(e) => setEditForm((f) => ({ ...f, tls_key: e.detail.value }))}
                      placeholder="-----BEGIN EC PRIVATE KEY-----"
                      rows={6}
                    />
                  </FormField>
                </>
              )}
            </SpaceBetween>
          </Form>
        )}

        {mode === "add-route" && (
          <Form>
            <SpaceBetween size="m">
              <FormField
                label="Path prefix"
                description="Requests whose path starts with this prefix are routed to the container. Leave empty or use / to match all paths."
              >
                <Input
                  value={routePathPrefix}
                  onChange={(e) => setRoutePathPrefix(e.detail.value)}
                  placeholder="/"
                />
              </FormField>
              <FormField label="Container FQDN" description='e.g. "ecouniversal" or "backend.myapp"' constraintText="Required">
                <Input
                  value={routeContainerFQDN}
                  onChange={(e) => setRouteContainerFQDN(e.detail.value)}
                  placeholder="ecouniversal"
                />
              </FormField>
              <FormField label="Container port" description="Port the container listens on" constraintText="Required">
                <Input
                  type="number"
                  value={routeContainerPort}
                  onChange={(e) => setRouteContainerPort(e.detail.value)}
                  placeholder="8080"
                />
              </FormField>
            </SpaceBetween>
          </Form>
        )}

        {mode === "regen-csr" && (
          <Form>
            <SpaceBetween size="m">
              <Alert type="info">
                All fields below are optional. The domain name <strong>{domain?.name}</strong> is always used as the Common Name and DNS SAN.
              </Alert>
              <FormField label="Common Name (CN)" description="Read-only — taken from the domain name">
                <Input value={domain?.name ?? ""} disabled />
              </FormField>
              <FormField label="Organization (O)">
                <Input
                  value={csrForm.organization ?? ""}
                  onChange={(e) => setCsrForm((f) => ({ ...f, organization: e.detail.value }))}
                  placeholder="Acme Corp"
                />
              </FormField>
              <FormField label="Organizational Unit (OU)">
                <Input
                  value={csrForm.organizational_unit ?? ""}
                  onChange={(e) => setCsrForm((f) => ({ ...f, organizational_unit: e.detail.value }))}
                  placeholder="Engineering"
                />
              </FormField>
              <FormField label="Country (C)" description="Two-letter ISO 3166 code, e.g. US">
                <Input
                  value={csrForm.country ?? ""}
                  onChange={(e) => setCsrForm((f) => ({ ...f, country: e.detail.value }))}
                  placeholder="US"
                />
              </FormField>
              <FormField label="State / Province (ST)">
                <Input
                  value={csrForm.state ?? ""}
                  onChange={(e) => setCsrForm((f) => ({ ...f, state: e.detail.value }))}
                  placeholder="California"
                />
              </FormField>
              <FormField label="Locality / City (L)">
                <Input
                  value={csrForm.locality ?? ""}
                  onChange={(e) => setCsrForm((f) => ({ ...f, locality: e.detail.value }))}
                  placeholder="San Francisco"
                />
              </FormField>
              <FormField label="Email Address">
                <Input
                  value={csrForm.email_address ?? ""}
                  onChange={(e) => setCsrForm((f) => ({ ...f, email_address: e.detail.value }))}
                  placeholder="admin@example.com"
                />
              </FormField>
            </SpaceBetween>
          </Form>
        )}

        {mode === "delete-confirm" && (
          <Alert type="warning">
            Delete <strong>{domain?.name}</strong>? This will also remove all routes attached to this domain. This cannot be undone.
          </Alert>
        )}
      </Modal>
    </ContentLayout>
  );
}
