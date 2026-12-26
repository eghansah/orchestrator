import { useCallback, useEffect, useState } from "react";
import {
  Box, Button, Checkbox, Container, ContentLayout, Flashbar, FlashbarProps, FormField, Header, Input,
  Select, SpaceBetween, Table,
} from "@cloudscape-design/components";
import { api, MTLSReport, MTLSSettingsRequest } from "../api";
import { Enforcement, when } from "../components/MTLS";

const option = (value: string) => ({ label: value, value });

export default function WorkloadMTLS() {
  const [report, setReport] = useState<MTLSReport | null>(null);
  const [ttlHours, setTTL] = useState("");
  const [renewHours, setRenew] = useState("");
  const [busy, setBusy] = useState(false);
  const [flash, setFlash] = useState<FlashbarProps.MessageDefinition[]>([]);

  const fail = (e: unknown) => setFlash([{ type: "error", content: String(e), id: "error", dismissible: true, onDismiss: () => setFlash([]) }]);
  const accept = (r: MTLSReport) => {
    setReport(r);
    setTTL(String(Number(r.cert_ttl_seconds) / 3600));
    setRenew(String(Number(r.renew_before_seconds) / 3600));
  };
  const load = useCallback(() => { api.getMTLS().then(accept).catch(fail); }, []);
  useEffect(load, [load]);

  async function run(action: () => Promise<MTLSReport>) {
    setBusy(true);
    setFlash([]);
    try {
      accept(await action());
    } catch (e) {
      fail(e);
    } finally {
      setBusy(false);
    }
  }
  const set = (req: Partial<MTLSSettingsRequest>) => run(() => api.setMTLSSettings(req));

  const exceptions = (report?.services ?? []).flatMap((s) =>
    s.replicas.filter((r) => r.enforcement !== "enforced").map((r) => ({ ...r, service: s.service })));

  return (
    <ContentLayout
      notifications={<Flashbar items={flash} />}
      header={<Header variant="h1" description="Mutual TLS between workloads, through a proxy beside each replica." actions={<Button iconName="refresh" onClick={load}>Refresh</Button>}>Workload mTLS</Header>}
    >
      {!report ? <Box>Loading…</Box> : (
        <SpaceBetween size="l">
          <Container header={<Header variant="h2">Cluster policy</Header>}>
            <SpaceBetween size="m">
              <FormField label="Mode" description="Move from off to permissive, wait for every replica, then to strict. Changing to or from off recreates containers one at a time.">
                <Select disabled={busy} selectedOption={option(report.mode)} options={["off", "permissive", "strict"].map(option)}
                  onChange={(e) => set({ mode: e.detail.selectedOption.value! })} />
              </FormField>
              <Checkbox disabled={busy} checked={report.prohibit_opt_out}
                description="No service may accept inbound plaintext, and workloads that cannot be protected are not placed."
                onChange={(e) => set({ prohibit_opt_out: e.detail.checked })}>
                Prohibit opt-outs
              </Checkbox>
              <FormField label="Default allowed callers" description="For services without a list of their own. The ingress is never included.">
                <Select disabled={busy} selectedOption={option(report.default_callers)} options={["any", "none"].map(option)}
                  onChange={(e) => set({ default_callers: e.detail.selectedOption.value! })} />
              </FormField>
              <FormField label="Certificate lifetime (hours)">
                <Input type="number" value={ttlHours} onChange={(e) => setTTL(e.detail.value)} />
              </FormField>
              <FormField label="Renew this long before expiry (hours)">
                <Input type="number" value={renewHours} onChange={(e) => setRenew(e.detail.value)} />
              </FormField>
              <Button loading={busy} onClick={() => set({
                cert_ttl_seconds: Math.round(Number(ttlHours) * 3600),
                renew_before_seconds: Math.round(Number(renewHours) * 3600),
              })}>Save certificate settings</Button>
            </SpaceBetween>
          </Container>

          <Table header={<Header variant="h2" actions={<Button disabled={busy} onClick={() => run(() => api.rotateMTLSCA("add"))}>Add CA</Button>}
              description="To rotate: add a CA, wait for every node to have it, activate it, wait for certificates to be reissued, then retire the old one.">Workload CA</Header>}
            items={report.cas} trackBy="id" empty="No CA yet."
            columnDefinitions={[
              { id: "id", header: "ID", cell: (c) => c.id },
              { id: "use", header: "Use", cell: (c) => (c.signing ? "signing" : "trusted") },
              { id: "expires", header: "Expires", cell: (c) => when(c.not_after) },
              { id: "act", header: "", cell: (c) => c.signing ? null : (
                <SpaceBetween direction="horizontal" size="xs">
                  <Button disabled={busy} onClick={() => run(() => api.rotateMTLSCA("activate", c.id))}>Activate</Button>
                  <Button disabled={busy} onClick={() => run(() => api.rotateMTLSCA("retire", c.id))}>Retire</Button>
                </SpaceBetween>
              ) },
            ]}
          />

          <Table header={<Header variant="h2" description="Every replica that is not enforced.">Exceptions</Header>}
            items={exceptions} trackBy="workload_id" empty="Every replica is enforced."
            columnDefinitions={[
              { id: "service", header: "Service", cell: (r) => r.service },
              { id: "replica", header: "Replica", cell: (r) => r.name },
              { id: "state", header: "Enforcement", cell: (r) => <Enforcement replica={r} /> },
              { id: "why", header: "Reason", cell: (r) => r.reason },
            ]}
          />

          <Table header={<Header variant="h2">Policy changes</Header>}
            items={report.audit} empty="No changes recorded."
            columnDefinitions={[
              { id: "at", header: "When", cell: (a) => when(a.at) },
              { id: "actor", header: "Who", cell: (a) => a.actor },
              { id: "service", header: "Service", cell: (a) => a.service || "(cluster)" },
              { id: "detail", header: "Change", cell: (a) => a.detail },
            ]}
          />
        </SpaceBetween>
      )}
    </ContentLayout>
  );
}
