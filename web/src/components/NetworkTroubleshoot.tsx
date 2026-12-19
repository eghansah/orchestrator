import React, { useState } from "react";
import Alert from "@cloudscape-design/components/alert";
import Box from "@cloudscape-design/components/box";
import Button from "@cloudscape-design/components/button";
import Container from "@cloudscape-design/components/container";
import ExpandableSection from "@cloudscape-design/components/expandable-section";
import FormField from "@cloudscape-design/components/form-field";
import Header from "@cloudscape-design/components/header";
import Input from "@cloudscape-design/components/input";
import SpaceBetween from "@cloudscape-design/components/space-between";
import StatusIndicator from "@cloudscape-design/components/status-indicator";
import Table from "./SortedTable";
import KeyValuePairs from "@cloudscape-design/components/key-value-pairs";
import { api, MeshCheck, MeshStatus, NetworkTroubleshootResponse, ProxyListeners, ResolverReport } from "../api";

function CheckStatus({ check, unknownLabel }: { check?: MeshCheck; unknownLabel?: string }) {
  if (!check || (!check.ok && !check.error)) {
    return <StatusIndicator type="pending">{unknownLabel ?? "Unknown"}</StatusIndicator>;
  }
  return check.ok ? (
    <StatusIndicator type="success">OK</StatusIndicator>
  ) : (
    <StatusIndicator type="error">{check.error}</StatusIndicator>
  );
}

const trafficLabel: Record<MeshStatus["traffic"], [string, "success" | "info" | "pending" | "stopped"]> = {
  verified: ["Verified (recent handshake with data)", "success"],
  configured: ["Configured, unverified — no recent handshake (idle is not an outage)", "info"],
  "single-node": ["Single node — no peers expected", "stopped"],
  unknown: ["Unknown — router status unavailable or stale", "pending"],
};

function ResolverSection({ resolvers }: { resolvers: ResolverReport }) {
  return (
    <SpaceBetween size="s">
      {resolvers.problem && (
        <Alert type="error" header="Containers cannot resolve svc.local">
          {resolvers.problem}
        </Alert>
      )}
      <Table
        header={
          <Header variant="h3" description={resolvers.expected ? `svc.local resolver: ${resolvers.expected} port ${resolvers.port}` : undefined}>
            Container resolvers
          </Header>
        }
        items={resolvers.containers ?? []}
        getName={(c) => c.container}
        columnDefinitions={[
          { id: "container", header: "Container", cell: (c) => c.container },
          { id: "ns", header: "Nameservers (in order)", cell: (c) => (c.nameservers ?? []).join(", ") || "—" },
          {
            id: "state",
            header: "svc.local",
            cell: (c) =>
              c.ok ? (
                <StatusIndicator type="success">Resolves</StatusIndicator>
              ) : (
                <StatusIndicator type="error">{c.problem || "Does not resolve"}</StatusIndicator>
              ),
          },
        ]}
        empty={<Box textAlign="center">No running managed containers.</Box>}
      />
    </SpaceBetween>
  );
}

function ProxySection({ proxy }: { proxy: ProxyListeners }) {
  const listeners = proxy.listeners ?? [];
  return (
    <SpaceBetween size="s">
      {proxy.error && <Alert type="error" header="Cannot read proxyd status">{proxy.error}</Alert>}
      {proxy.stale && (
        <Alert type="warning" header="proxyd is not reporting">
          Last update {proxy.updated_at} (pid {proxy.pid}). It is probably not running; check
          {" "}<code>systemctl status proxyd</code>.
        </Alert>
      )}
      <Table
        header={<Header variant="h3">Service listeners (proxyd)</Header>}
        items={listeners}
        getName={(l) => l.addr}
        columnDefinitions={[
          { id: "addr", header: "Address", cell: (l) => l.addr },
          { id: "service", header: "Service", cell: (l) => l.service },
          {
            id: "state",
            header: "State",
            cell: (l) =>
              l.ready ? (
                <StatusIndicator type="success">Listening</StatusIndicator>
              ) : (
                <StatusIndicator type="error">
                  {l.error || "Not listening"} ({l.attempts ?? 0} failed binds, retrying)
                </StatusIndicator>
              ),
          },
          { id: "backends", header: "Backends", cell: (l) => (l.backends ?? []).join(", ") || "—" },
        ]}
        empty={<Box textAlign="center">No service ports configured.</Box>}
      />
    </SpaceBetween>
  );
}

function MeshSection({ mesh }: { mesh: MeshStatus }) {
  const [label, type] = trafficLabel[mesh.traffic] ?? trafficLabel.unknown;
  const peers = mesh.router?.peers ?? [];
  return (
    <SpaceBetween size="s">
      <Header variant="h3">Mesh</Header>
      {(mesh.pending_compose?.length ?? 0) > 0 && (
        <Alert type="warning" header="Mesh migration incomplete">
          Compose projects awaiting recovery (retrying): {mesh.pending_compose!.join(", ")}
        </Alert>
      )}
      {(mesh.needs_recreation?.length ?? 0) > 0 && (
        <Alert type="info" header="Containers need recreation for mesh discovery">
          {mesh.needs_recreation!.join("; ")}
        </Alert>
      )}
      <KeyValuePairs
        columns={3}
        items={[
          { label: "Subnet / gateway", value: `${mesh.subnet || "—"} via ${mesh.gateway || "—"}` },
          { label: "Traffic", value: <StatusIndicator type={type}>{label}</StatusIndicator> },
          { label: "Network", value: <CheckStatus check={mesh.network} /> },
          { label: "Gateway address", value: <CheckStatus check={mesh.router?.gateway} unknownLabel="Unavailable" /> },
          { label: "Gateway DNS", value: <CheckStatus check={mesh.router?.dns} unknownLabel="Unavailable" /> },
          { label: "UDP forward", value: <CheckStatus check={mesh.udp_forward} /> },
          {
            label: "Peers",
            value: `${mesh.configured_peers} configured of ${mesh.expected_peers} other nodes`,
          },
          {
            label: "Last good network check",
            value: mesh.last_reconcile ? new Date(mesh.last_reconcile).toLocaleString() : "—",
          },
          {
            label: "Router observed",
            value: mesh.router
              ? `${new Date(mesh.router.observed_at).toLocaleString()}${mesh.router_stale ? " (stale)" : ""}`
              : "—",
          },
        ]}
      />
      {(mesh.network_drift?.length ?? 0) > 0 && (
        <Alert type="error" header="Mesh network drift">
          {mesh.network_drift!.join("; ")}
        </Alert>
      )}
      {mesh.last_error && <Alert type="error" header="Last error">{mesh.last_error}</Alert>}
      {peers.length > 0 && (
        <Table
          items={peers}
          getName={(p) => p.public_key}
          columnDefinitions={[
            { id: "key", header: "Public key", cell: (p) => <code>{p.public_key}</code> },
            { id: "endpoint", header: "Endpoint", cell: (p) => p.endpoint || "—" },
            { id: "allowed", header: "Allowed IPs", cell: (p) => (p.allowed_ips ?? []).join(", ") || "—" },
            {
              id: "handshake",
              header: "Last handshake",
              cell: (p) => (p.last_handshake ? new Date(p.last_handshake).toLocaleString() : "Never"),
            },
            { id: "rx", header: "Received", cell: (p) => `${p.rx_bytes} B` },
            { id: "tx", header: "Sent", cell: (p) => `${p.tx_bytes} B` },
          ]}
        />
      )}
    </SpaceBetween>
  );
}

// On-demand network analysis + connectivity testing. Deliberately not a
// background poller like SystemWarnings — this can spin up throwaway
// containers, so it only runs when the user asks for it.
export default function NetworkTroubleshoot() {
  const [target, setTarget] = useState("");
  const [running, setRunning] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [result, setResult] = useState<NetworkTroubleshootResponse | null>(null);

  async function run() {
    setRunning(true);
    setError(null);
    try {
      const data = await api.troubleshootNetwork(target.trim());
      setResult(data);
    } catch (e) {
      setError(String(e));
    } finally {
      setRunning(false);
    }
  }

  function downloadReport() {
    if (!result) return;
    const blob = new Blob([JSON.stringify(result.report, null, 2)], {
      type: "application/json",
    });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = `network-troubleshoot-${result.report.generated_at.replace(/[:.]/g, "-")}.json`;
    a.click();
    URL.revokeObjectURL(url);
  }

  const report = result?.report;

  return (
    <Container header={<Header variant="h2">Network troubleshooter</Header>}>
      <SpaceBetween size="l">
        <FormField
          label="Target (optional)"
          description="host:port to test-connect to from inside each of this node's container networks. Leave empty to only analyze network/subnet setup."
        >
          <SpaceBetween direction="horizontal" size="xs">
            <Input
              value={target}
              onChange={(e) => setTarget(e.detail.value)}
              placeholder="10.0.0.5:443"
            />
            <Button variant="primary" loading={running} onClick={run}>
              Run
            </Button>
          </SpaceBetween>
        </FormField>

        {error && <Alert type="error">{error}</Alert>}

        {report && (
          <SpaceBetween size="l">
            {(report.overlaps?.length ?? 0) > 0 && (
              <SpaceBetween size="s">
                {report.overlaps.map((o, i) => (
                  <Alert key={i} type="warning" header="Subnet collision found">
                    Network <strong>{o.network}</strong> ({o.network_subnet}) overlaps this
                    node's real interface <strong>{o.interface}</strong> ({o.interface_cidr}).
                    Containers on this network will treat traffic to that interface's LAN as
                    an on-link peer instead of routing it out, so it silently never arrives —
                    this is a likely cause of broken external connectivity.
                  </Alert>
                ))}
              </SpaceBetween>
            )}

            <Table
              header={<Header variant="h3">Networks</Header>}
              items={report.networks ?? []}
              columnDefinitions={[
                { id: "name", header: "Name", cell: (n) => n.name },
                { id: "subnet", header: "Subnet", cell: (n) => n.subnet || "—" },
                { id: "gateway", header: "Gateway", cell: (n) => n.gateway || "—" },
                { id: "bridge", header: "Bridge device", cell: (n) => n.bridge_device || "—" },
                {
                  id: "internal",
                  header: "Internal",
                  cell: (n) =>
                    n.internal ? (
                      <StatusIndicator type="success">Yes</StatusIndicator>
                    ) : (
                      <StatusIndicator type="info">No</StatusIndicator>
                    ),
                },
              ]}
              empty={<Box textAlign="center">No networks found.</Box>}
            />

            {report.mesh && <MeshSection mesh={report.mesh} />}

            {report.resolvers && <ResolverSection resolvers={report.resolvers} />}

            {report.proxy && <ProxySection proxy={report.proxy} />}

            {report.conn_tests && report.conn_tests.length > 0 && (
              <Table
                header={<Header variant="h3">Connectivity tests</Header>}
                items={report.conn_tests}
                getName={(test) => test.networks.join(" + ")}
                columnDefinitions={[
                  {
                    id: "networks",
                    header: "Networks",
                    cell: (c) => c.networks.join(" + "),
                  },
                  { id: "target", header: "Target", cell: (c) => c.target },
                  {
                    id: "dns",
                    header: "DNS",
                    cell: (c) =>
                      c.dns_error ? (
                        <StatusIndicator type="error">{c.dns_error}</StatusIndicator>
                      ) : c.resolved_ips?.length ? (
                        `${c.resolved_ips.join(", ")}${c.resolver ? ` (via ${c.resolver})` : ""}`
                      ) : (
                        "—"
                      ),
                  },
                  { id: "stage", header: "Failed stage", cell: (c) => c.stage || "—" },
                  {
                    id: "result",
                    header: "Result",
                    cell: (c) =>
                      c.success ? (
                        <StatusIndicator type="success">
                          OK ({c.latency_ms ?? 0}ms)
                        </StatusIndicator>
                      ) : (
                        <StatusIndicator type="error">{c.error || "failed"}</StatusIndicator>
                      ),
                  },
                ]}
              />
            )}

            {report.conn_tests?.some((c) => c.routes && c.routes.length > 0) && (
              <ExpandableSection headerText="Route tables (from inside each probe container)">
                <SpaceBetween size="s">
                  {report.conn_tests.map((c, i) =>
                    c.routes && c.routes.length > 0 ? (
                      <Box key={i}>
                        <strong>{c.networks.join(" + ")}</strong>
                        <ul>
                          {c.routes.map((r, j) => (
                            <li key={j}>
                              <code>{r}</code>
                            </li>
                          ))}
                        </ul>
                      </Box>
                    ) : null,
                  )}
                </SpaceBetween>
              </ExpandableSection>
            )}

            <SpaceBetween direction="horizontal" size="xs">
              <Button onClick={downloadReport}>Download report (JSON)</Button>
            </SpaceBetween>
            {result?.log_path && (
              <Box color="text-body-secondary" fontSize="body-s">
                Also saved on this node at: <code>{result.log_path}</code>
              </Box>
            )}
          </SpaceBetween>
        )}
      </SpaceBetween>
    </Container>
  );
}
