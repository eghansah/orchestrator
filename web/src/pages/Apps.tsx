import { useEffect, useState } from "react";
import Box from "@cloudscape-design/components/box";
import Button from "@cloudscape-design/components/button";
import ContentLayout from "@cloudscape-design/components/content-layout";
import Flashbar from "@cloudscape-design/components/flashbar";
import Header from "@cloudscape-design/components/header";
import SpaceBetween from "@cloudscape-design/components/space-between";
import Table from "../components/SortedTable";
import { api, AppSummary } from "../api";

export default function Apps({ onNavigate }: { onNavigate: (page: string) => void }) {
  const [apps, setApps] = useState<AppSummary[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");

  async function load() {
    setLoading(true);
    try {
      setApps(await api.listApps());
      setError("");
    } catch (e) {
      setError(String(e));
    } finally {
      setLoading(false);
    }
  }

  useEffect(() => { load(); }, []);

  return (
    <ContentLayout
      header={
        <Header
          variant="h1"
          description="Apps deployed with ctl deploy. To change one, edit its file and deploy it again."
          actions={<Button iconName="refresh" onClick={load}>Refresh</Button>}
        >
          Apps
        </Header>
      }
    >
      <SpaceBetween size="m">
        {error && <Flashbar items={[{ type: "error", content: error, id: "error" }]} />}
        <Table
          loading={loading}
          loadingText="Loading apps…"
          empty={<Box textAlign="center" color="inherit">No apps deployed</Box>}
          columnDefinitions={[
            {
              id: "name", header: "Name", sortingField: "name",
              cell: (a) => <Button variant="inline-link" onClick={() => onNavigate(`app-${a.name}`)}>{a.name}</Button>,
            },
            { id: "live", header: "Live release", cell: (a) => a.live || "—" },
            { id: "status", header: "Latest release", cell: (a) => a.state || (a.latest ? `${a.latest}: ${a.status}` : "—") },
            { id: "replicas", header: "Instances", cell: (a) => a.replicas || "—" },
            { id: "domain", header: "Domain", cell: (a) => a.domain || "—" },
          ]}
          items={apps}
        />
      </SpaceBetween>
    </ContentLayout>
  );
}
