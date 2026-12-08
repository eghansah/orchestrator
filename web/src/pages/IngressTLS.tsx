import { useCallback, useEffect, useState } from "react";
import {
  Box, Button, Checkbox, Container, ContentLayout, Flashbar, FlashbarProps,
  FormField, Header, Input, Select, SpaceBetween, Textarea,
} from "@cloudscape-design/components";
import { api, IngressTLSPolicy } from "../api";

export default function IngressTLS() {
  const [policy, setPolicy] = useState<IngressTLSPolicy | null>(null);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [flash, setFlash] = useState<FlashbarProps.MessageDefinition[]>([]);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      setPolicy(await api.getIngressTLSPolicy());
    } catch (e) {
      setFlash([{ type: "error", content: String(e), id: "load", dismissible: true }]);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => { load(); }, [load]);

  async function save() {
    if (!policy) return;
    setSaving(true);
    try {
      const saved = await api.setIngressTLSPolicy(policy);
      setPolicy(saved);
      setFlash([{ type: "success", content: "HTTPS policy saved. Ingress nodes will reload HAProxy shortly.", id: "saved", dismissible: true }]);
    } catch (e) {
      setFlash([{ type: "error", content: String(e), id: "save", dismissible: true }]);
    } finally {
      setSaving(false);
    }
  }

  return (
    <ContentLayout
      notifications={<Flashbar items={flash} />}
      header={<Header variant="h1" description="Cluster-wide HTTPS settings for HAProxy ingress." actions={<Button iconName="refresh" onClick={load}>Refresh</Button>}>HTTPS policy</Header>}
    >
      <Container header={<Header variant="h2">TLS and browser security</Header>}>
        {loading ? <Box>Loading HTTPS policy…</Box> : !policy ? <Box>No HTTPS policy available.</Box> : (
          <SpaceBetween size="l">
            <FormField label="Minimum TLS version" description="TLS 1.3 is stricter; TLS 1.2 supports older clients with the allowed ciphers below.">
              <Select
                selectedOption={{ label: policy.min_version, value: policy.min_version }}
                options={[{ label: "TLSv1.2", value: "TLSv1.2" }, { label: "TLSv1.3", value: "TLSv1.3" }]}
                onChange={(e) => setPolicy({ ...policy, min_version: e.detail.selectedOption.value as IngressTLSPolicy["min_version"] })}
              />
            </FormField>
            <FormField label="TLS 1.2 cipher suites" description="Colon-separated OpenSSL names. You can remove or reorder suites; only ECDHE AEAD suites are accepted.">
              <Textarea value={policy.tls12_ciphers} rows={3} onChange={(e) => setPolicy({ ...policy, tls12_ciphers: e.detail.value })} />
            </FormField>
            <FormField label="TLS 1.3 cipher suites" description="Colon-separated TLS 1.3 names. You can remove or reorder the approved suites.">
              <Textarea value={policy.tls13_ciphers} rows={2} onChange={(e) => setPolicy({ ...policy, tls13_ciphers: e.detail.value })} />
            </FormField>
            <Checkbox checked={policy.strict_sni} onChange={(e) => setPolicy({ ...policy, strict_sni: e.detail.checked })}>
              Require SNI to match a loaded certificate
            </Checkbox>
            <Checkbox checked={policy.redirect_http} onChange={(e) => setPolicy({ ...policy, redirect_http: e.detail.checked })}>
              Redirect HTTP to HTTPS for hosts with certificates
            </Checkbox>
            <FormField label="HSTS max-age (seconds)" description="0 tells browsers to clear a previously cached HSTS policy. Maximum: 63072000 seconds (two years).">
              <Input type="number" value={String(policy.hsts_max_age)} onChange={(e) => setPolicy({ ...policy, hsts_max_age: Number(e.detail.value) })} />
            </FormField>
            <Box><Button variant="primary" loading={saving} onClick={save}>Save HTTPS policy</Button></Box>
          </SpaceBetween>
        )}
      </Container>
    </ContentLayout>
  );
}
