import { useCallback, useEffect, useState } from "react";
import {
  Alert, Box, Button, Checkbox, Container, FormField, Header, Input, SpaceBetween, StatusIndicator, Table,
} from "@cloudscape-design/components";
import { api, MTLSPolicyRequest, MTLSReport, MTLSReplica } from "../api";

const KIND = {
  enforced: "success", permissive: "warning", "opted-out": "warning",
  "not-enforced": "error", unsupported: "stopped",
} as const;

export function Enforcement({ replica }: { replica: MTLSReplica }) {
  return <StatusIndicator type={KIND[replica.enforcement] ?? "info"}>{replica.enforcement}</StatusIndicator>;
}

export function when(unix: string) {
  return Number(unix) > 0 ? new Date(Number(unix) * 1000).toLocaleString() : "—";
}

export function certHealth(r: MTLSReplica) {
  const left = Number(r.cert_not_after) * 1000 - Date.now();
  if (Number(r.cert_not_after) === 0) return <StatusIndicator type="stopped">no certificate</StatusIndicator>;
  if (left <= 0) return <StatusIndicator type="error">expired {when(r.cert_not_after)}</StatusIndicator>;
  if (r.renewal_error) return <StatusIndicator type="warning">renewal failing; valid until {when(r.cert_not_after)}</StatusIndicator>;
  return <StatusIndicator type="success">valid until {when(r.cert_not_after)}</StatusIndicator>;
}

// MTLSPanel shows and changes one service's workload mTLS policy. It is found
// by name, or by the ID of one of its replicas.
export default function MTLSPanel({ service, workloadId }: { service?: string; workloadId?: string }) {
  const [report, setReport] = useState<MTLSReport | null>(null);
  const [callers, setCallers] = useState<string | null>(null); // null = not being edited
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const load = useCallback(() => {
    api.getMTLS().then(setReport).catch((e) => setError(String(e)));
  }, []);
  useEffect(() => {
    load();
    const t = setInterval(load, 5000);
    return () => clearInterval(t);
  }, [load]);

  const found = report?.services.find((s) =>
    service ? s.service === service : s.replicas.some((r) => r.workload_id === workloadId));
  if (!report || !found) return error ? <Alert type="error">{error}</Alert> : null;
  const svc = found;

  async function change(req: Omit<MTLSPolicyRequest, "service">) {
    setBusy(true);
    setError("");
    try {
      await api.setMTLSPolicy({ service: svc.service, ...req });
      setCallers(null);
      load();
    } catch (e) {
      setError(String(e));
    } finally {
      setBusy(false);
    }
  }

  const exceptions = [
    svc.opt_out_effective && "Accepts inbound plaintext (opted out).",
    svc.inbound_opt_out && !svc.opt_out_effective && "An opt-out is recorded but has no effect: this cluster prohibits opt-outs.",
    svc.ports.length === 0 && "Declares no ports, so nothing can call it through a name.",
  ].filter(Boolean) as string[];

  return (
    <Container header={<Header variant="h2" description={`Identity “${svc.service}”. Configured mode: ${report.mode}. Enforcement below is what each node observed.`}>Workload mTLS</Header>}>
      <SpaceBetween size="m">
        {error && <Alert type="error">{error}</Alert>}
        {exceptions.map((x) => <Alert key={x} type="warning">{x}</Alert>)}
        <FormField
          label="Allowed callers"
          description={'Comma-separated service names. "ingress" admits the ingress, "*" any workload, empty nobody.'}
        >
          {callers === null ? (
            <SpaceBetween direction="horizontal" size="xs">
              <Box>{svc.allowed_callers.join(", ") || "(none)"}{svc.restrict_callers ? "" : " — cluster default"}</Box>
              <Button onClick={() => setCallers(svc.allowed_callers.join(", "))}>Edit</Button>
              {svc.restrict_callers && <Button loading={busy} onClick={() => change({ restrict_callers: false })}>Use default</Button>}
            </SpaceBetween>
          ) : (
            <SpaceBetween direction="horizontal" size="xs">
              <Input value={callers} onChange={(e) => setCallers(e.detail.value)} />
              <Button variant="primary" loading={busy}
                onClick={() => change({ restrict_callers: true, allowed_callers: callers.split(",").map((c) => c.trim()).filter(Boolean) })}>
                Save
              </Button>
              <Button onClick={() => setCallers(null)}>Cancel</Button>
            </SpaceBetween>
          )}
        </FormField>
        <Checkbox checked={svc.inbound_opt_out} disabled={busy || (report.prohibit_opt_out && !svc.inbound_opt_out)}
          description={report.prohibit_opt_out ? "Prohibited for this cluster." : "Calls it makes still use its identity."}
          onChange={(e) => change({ inbound_opt_out: e.detail.checked })}>
          Accept inbound plaintext (opt out)
        </Checkbox>
        <Checkbox checked={svc.proxy_protocol} disabled={busy}
          description="Only for an application that expects a PROXY v2 header."
          onChange={(e) => change({ proxy_protocol: e.detail.checked })}>
          Send PROXY protocol to the application
        </Checkbox>
        {svc.updated_by && <Box variant="small">Policy last changed by {svc.updated_by}, {when(svc.updated_at)}.</Box>}
        <Table variant="embedded" items={svc.replicas} trackBy="workload_id"
          columnDefinitions={[
            { id: "name", header: "Replica", cell: (r) => r.name },
            { id: "node", header: "Node", cell: (r) => r.node_id || "—" },
            { id: "state", header: "Enforcement", cell: (r) => <Enforcement replica={r} /> },
            { id: "cert", header: "Certificate", cell: certHealth },
            { id: "why", header: "Detail", cell: (r) => r.renewal_error ? `Renewal: ${r.renewal_error}` : r.reason || "—" },
          ]}
        />
      </SpaceBetween>
    </Container>
  );
}
