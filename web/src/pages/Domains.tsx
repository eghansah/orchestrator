import { useCallback, useEffect, useState } from "react";
import {
  Alert,
  Badge,
  Button,
  Checkbox,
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
import { api, Domain, CreateDomainRequest, ACMEDomainRequest } from "../api";
import { formatAge } from "../api";

interface Props {
  onNavigate: (page: string) => void;
}

export default function Domains({ onNavigate }: Props) {
  const [domains, setDomains] = useState<Domain[]>([]);
  const [loading, setLoading] = useState(true);
  const [flash, setFlash] = useState<FlashbarProps.MessageDefinition[]>([]);
  const [showCreate, setShowCreate] = useState(false);
  const [showCredentials, setShowCredentials] = useState(false);
  const [form, setForm] = useState<CreateDomainRequest>({ name: "", tls_cert: "", tls_key: "" });
  const [generated, setGenerated] = useState<Domain | null>(null);

  const load = useCallback(async () => {
    try {
      const data = await api.listDomains();
      setDomains(data ?? []);
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => { load(); }, [load]);

  function addFlash(type: FlashbarProps.Type, msg: string) {
    const id = String(Date.now());
    setFlash((f) => [
      ...f,
      { type, content: msg, id, dismissible: true, onDismiss: () => setFlash((f) => f.filter((x) => x.id !== id)) },
    ]);
  }

  function openCreate() {
    setForm({ name: "", tls_cert: "", tls_key: "", certificate_source: "manual", pki_mount: "pki", pki_role: "", cert_ttl_seconds: 2592000, acme: { enabled: true, email: "", staging: false, accept_tos: false } });
    setShowCreate(true);
  }

  function closeCreate() {
    setShowCreate(false);
    setForm({ name: "", tls_cert: "", tls_key: "" });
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

  async function handleCreate() {
    if (!form.name) { addFlash("error", "Domain name is required"); return; }
    try {
      const resp = await api.createDomain(form);
      const userProvidedCert = form.certificate_source === "openbao" || form.certificate_source === "acme" || !!(form.tls_cert && form.tls_key);
      closeCreate();
      load();
      if (!userProvidedCert) {
        setGenerated(resp);
        setShowCredentials(true);
      } else {
        addFlash("success", `Domain ${resp.name} created`);
      }
    } catch (e) {
      addFlash("error", String(e));
    }
  }

  async function handleToggle(domain: Domain) {
    try {
      const resp = await api.toggleDomain(domain.id);
      addFlash("success", `${resp.name} ${resp.enabled ? "enabled" : "disabled"}`);
      load();
    } catch (e) {
      addFlash("error", String(e));
    }
  }

  return (
    <ContentLayout
      notifications={<Flashbar items={flash} />}
      header={
        <Header
          variant="h1"
          description="Named TLS certificates for HTTPS ingress termination. Domains are matched by SNI hostname."
          actions={<Button iconName="refresh" onClick={load}>Refresh</Button>}
        >
          Domains
        </Header>
      }
    >
      <Table
        loading={loading}
        loadingText="Loading domains"
        header={
          <Header
            actions={
              <Button variant="primary" onClick={openCreate}>
                Create domain
              </Button>
            }
          >
            Domains
          </Header>
        }
        columnDefinitions={[
          {
            id: "name",
            header: "Name",
            cell: (d) => (
              <Button variant="inline-link" onClick={() => onNavigate("domain-" + d.id)}>
                {d.name}
              </Button>
            ),
          },
          {
            id: "status",
            header: "Status",
            cell: (d) =>
              d.enabled ? (
                <Badge color="green">Enabled</Badge>
              ) : (
                <Badge color="grey">Disabled</Badge>
              ),
          },
          { id: "age", header: "Age", cell: (d) => formatAge(d.created_at) },
          {
            id: "actions",
            header: "",
            cell: (d) => (
              <Button variant="inline-link" onClick={() => handleToggle(d)}>
                {d.enabled ? "Disable" : "Enable"}
              </Button>
            ),
          },
        ]}
        items={domains}
        empty="No domains"
      />

      {/* Create domain modal */}
      <Modal
        visible={showCreate}
        onDismiss={closeCreate}
        header="Create domain"
        footer={
          <SpaceBetween direction="horizontal" size="xs">
            <Button variant="link" onClick={closeCreate}>Cancel</Button>
            <Button variant="primary" onClick={handleCreate}>Create</Button>
          </SpaceBetween>
        }
      >
        <Form>
          <SpaceBetween size="m">
            <FormField
              label="Domain name"
              description="Hostname matched by SNI, e.g. api.example.com"
              constraintText="Required — must be unique"
            >
              <Input
                value={form.name ?? ""}
                onChange={(e) => setForm((f) => ({ ...f, name: e.detail.value }))}
                placeholder="api.example.com"
              />
            </FormField>
            <Checkbox
              checked={form.certificate_source === "openbao"}
              onChange={(e) => setForm((f) => ({ ...f, certificate_source: e.detail.checked ? "openbao" : "manual" }))}
            >
              Issue and renew this domain's certificate with OpenBao
            </Checkbox>
            <Checkbox
              checked={form.certificate_source === "acme"}
              onChange={(e) => setForm((f) => ({ ...f, certificate_source: e.detail.checked ? "acme" : "manual" }))}
            >
              Get and renew this domain's certificate from Let's Encrypt (ACME)
            </Checkbox>
            {form.certificate_source === "openbao" ? (
              <>
                <Alert type="info">OpenBao must have a PKI intermediate and a signing role for this hostname. The orchestrator uses its configured OpenBao connection.</Alert>
                <FormField label="PKI mount" description="Separate from the KV mount used for Secrets.">
                  <Input value={form.pki_mount ?? ""} onChange={(e) => setForm((f) => ({ ...f, pki_mount: e.detail.value }))} placeholder="pki" />
                </FormField>
                <FormField label="Signing role">
                  <Input value={form.pki_role ?? ""} onChange={(e) => setForm((f) => ({ ...f, pki_role: e.detail.value }))} placeholder="ingress-domains" />
                </FormField>
                <FormField label="Requested certificate lifetime (days)" description="OpenBao may apply a shorter role limit. Allowed: 1 hour to 90 days.">
                  <Input type="number" value={String((form.cert_ttl_seconds ?? 2592000) / 86400)} onChange={(e) => setForm((f) => ({ ...f, cert_ttl_seconds: Math.round(Number(e.detail.value) * 86400) }))} />
                </FormField>
              </>
            ) : form.certificate_source === "acme" ? (
              <>
                <Alert type="info">
                  The leader requests the certificate within a minute and renews it 30 days before it expires. The name must be public, point at this cluster, and reach ingressd on port 80 (the CA fetches /.well-known/acme-challenge/ over plain HTTP). Wildcards are not supported.
                </Alert>
                <FormField label="Account email" description="The CA sends expiry and problem notices here.">
                  <Input value={form.acme?.email ?? ""} onChange={(e) => setForm((f) => ({ ...f, acme: { ...(f.acme as ACMEDomainRequest), email: e.detail.value } }))} placeholder="ops@example.com" />
                </FormField>
                <Checkbox checked={!!form.acme?.staging} onChange={(e) => setForm((f) => ({ ...f, acme: { ...(f.acme as ACMEDomainRequest), staging: e.detail.checked } }))}>
                  Use Let's Encrypt staging (certificates are not trusted by browsers; use it to test)
                </Checkbox>
                <Checkbox checked={!!form.acme?.accept_tos} onChange={(e) => setForm((f) => ({ ...f, acme: { ...(f.acme as ACMEDomainRequest), accept_tos: e.detail.checked } }))}>
                  I accept the CA's terms of service
                </Checkbox>
              </>
            ) : (
              <>
            <FormField
              label="TLS Certificate (PEM)"
              description="Leave empty to auto-generate a self-signed certificate"
            >
              <Textarea
                value={form.tls_cert ?? ""}
                onChange={(e) => setForm((f) => ({ ...f, tls_cert: e.detail.value }))}
                placeholder="-----BEGIN CERTIFICATE-----"
                rows={6}
              />
            </FormField>
            <FormField
              label="TLS Private Key (PEM)"
              description="Leave empty to auto-generate alongside the certificate"
            >
              <Textarea
                value={form.tls_key ?? ""}
                onChange={(e) => setForm((f) => ({ ...f, tls_key: e.detail.value }))}
                placeholder="-----BEGIN EC PRIVATE KEY-----"
                rows={6}
              />
            </FormField>
              </>
            )}
          </SpaceBetween>
        </Form>
      </Modal>

      {/* Credentials modal — shown after auto-generate on create */}
      <Modal
        visible={showCredentials}
        onDismiss={() => setShowCredentials(false)}
        header="Credentials generated"
        footer={
          <Button
            variant="primary"
            onClick={() => {
              addFlash("success", `Domain ${generated?.name} created`);
              setShowCredentials(false);
              setGenerated(null);
            }}
          >
            Done
          </Button>
        }
      >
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
              description="Submit this to your CA to get a signed certificate. Use 'Import signed cert' on the domain detail page once you receive it."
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
      </Modal>
    </ContentLayout>
  );
}
