import { useEffect, useState } from "react";
import Box from "@cloudscape-design/components/box";
import Button from "@cloudscape-design/components/button";
import ColumnLayout from "@cloudscape-design/components/column-layout";
import Container from "@cloudscape-design/components/container";
import ContentLayout from "@cloudscape-design/components/content-layout";
import Flashbar from "@cloudscape-design/components/flashbar";
import Header from "@cloudscape-design/components/header";
import SpaceBetween from "@cloudscape-design/components/space-between";
import Table from "../components/SortedTable";
import { api, AppDetail as App, formatAge } from "../api";

function Field({ label, value }: { label: string; value: React.ReactNode }) {
  return (
    <div>
      <Box variant="awsui-key-label">{label}</Box>
      <div style={{ wordBreak: "break-all" }}>{value || "—"}</div>
    </div>
  );
}

export default function AppDetail({ name, onNavigate }: { name: string; onNavigate: (page: string) => void }) {
  const [app, setApp] = useState<App | null>(null);
  const [error, setError] = useState("");
  const [revealed, setRevealed] = useState(false);

  async function load() {
    try {
      setApp(await api.getApp(name));
      setError("");
    } catch (e) {
      setError(String(e));
    }
  }

  useEffect(() => { setRevealed(false); load(); }, [name]);

  async function download(release?: number) {
    try {
      const url = URL.createObjectURL(await api.exportApp(name, release));
      const a = document.createElement("a");
      a.href = url;
      a.download = `${name}-compose.yaml`;
      a.click();
      URL.revokeObjectURL(url);
    } catch (e) {
      setError(String(e));
    }
  }

  const env = Object.entries(app?.env ?? {}).map(([key, value]) => ({ name: key, value }));

  return (
    <ContentLayout
      header={
        <Header
          variant="h1"
          description="Read-only. To change the app, edit its file and run ctl deploy."
          actions={
            <SpaceBetween direction="horizontal" size="xs">
              <Button onClick={() => onNavigate("apps")}>All apps</Button>
              <Button iconName="refresh" ariaLabel="Refresh" onClick={load} />
              <Button variant="primary" iconName="download" disabled={!app?.shown} onClick={() => download()}>
                Export Compose file
              </Button>
            </SpaceBetween>
          }
        >
          {name}
        </Header>
      }
    >
      <SpaceBetween size="m">
        {error && <Flashbar items={[{ type: "error", content: error, id: "error" }]} />}
        {app && (
          <>
            <Container
              header={
                <Header variant="h2" description="The export is generated from these settings, including environment values. It is not your original file: comments are not kept.">
                  {app.shown === app.live ? `Live release ${app.shown}` : `Release ${app.shown} (not live)`}
                </Header>
              }
            >
              <ColumnLayout columns={3} variant="text-grid">
                <Field label="Image" value={app.tag} />
                <Field label="Pinned image" value={app.image} />
                <Field label="State" value={app.state || app.status} />
                <Field label="Port" value={app.port} />
                <Field label="Instances" value={app.replicas} />
                <Field label="Health path" value={app.health} />
                <Field label="Domain" value={app.domain} />
              </ColumnLayout>
            </Container>

            <Table
              header={
                <Header
                  variant="h2"
                  actions={env.length > 0 && <Button onClick={() => setRevealed(!revealed)}>{revealed ? "Hide values" : "Show values"}</Button>}
                >
                  Environment
                </Header>
              }
              empty={<Box textAlign="center" color="inherit">No environment variables</Box>}
              columnDefinitions={[
                { id: "name", header: "Name", cell: (e) => e.name, sortingField: "name" },
                { id: "value", header: "Value", cell: (e) => (revealed ? e.value : "••••••") },
              ]}
              items={env}
            />

            <Table
              header={<Header variant="h2" description="Names only. Values are never shown.">Secrets</Header>}
              empty={<Box textAlign="center" color="inherit">No secrets</Box>}
              columnDefinitions={[
                { id: "name", header: "File", cell: (s) => s.target || `/run/secrets/${s.name}` },
                { id: "env", header: "Variable", cell: (s) => s.env || "-" },
                { id: "source", header: "Source", cell: (s) => (s.global ? `Global secret ${s.global}` : "The app's own") },
              ]}
              items={app.secrets ?? []}
            />

            <Table
              header={<Header variant="h2">Releases</Header>}
              columnDefinitions={[
                { id: "number", header: "Release", cell: (r) => (r.number === app.live ? `${r.number} (live)` : r.number) },
                { id: "status", header: "Status", cell: (r) => r.status },
                { id: "age", header: "Created", cell: (r) => `${formatAge(r.createdAt)} ago` },
                { id: "image", header: "Image", cell: (r) => r.image },
                { id: "note", header: "Note", cell: (r) => r.error || (r.rollbackOf ? `Restores release ${r.rollbackOf}` : "") },
                { id: "export", header: "", cell: (r) => <Button variant="inline-link" onClick={() => download(r.number)}>Export</Button> },
              ]}
              items={app.releases}
              wrapLines
            />
          </>
        )}
      </SpaceBetween>
    </ContentLayout>
  );
}
