import { useEffect, useState } from "react";
import Box from "@cloudscape-design/components/box";
import Button from "@cloudscape-design/components/button";
import ContentLayout from "@cloudscape-design/components/content-layout";
import Flashbar, { FlashbarProps } from "@cloudscape-design/components/flashbar";
import Header from "@cloudscape-design/components/header";
import Modal from "@cloudscape-design/components/modal";
import SpaceBetween from "@cloudscape-design/components/space-between";
import Table from "../components/SortedTable";
import { api, DeletedItem, formatAge } from "../api";

const date = (unixSec: number) => new Date(unixSec * 1000).toLocaleDateString();

export default function DeletedItems() {
  const [items, setItems] = useState<DeletedItem[]>([]);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState<string | null>(null);
  const [doomed, setDoomed] = useState<DeletedItem | null>(null);
  const [flash, setFlash] = useState<FlashbarProps.MessageDefinition[]>([]);

  function addFlash(type: FlashbarProps.Type, msg: string) {
    const id = String(Date.now());
    setFlash((f) => [...f, { type, content: msg, id, dismissible: true, onDismiss: () => setFlash((f) => f.filter((x) => x.id !== id)) }]);
  }

  async function load() {
    setLoading(true);
    try {
      setItems(await api.listDeleted());
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setLoading(false);
    }
  }

  useEffect(() => { load(); }, []);

  async function act(name: string, action: () => Promise<unknown>, done: string) {
    setBusy(name);
    try {
      await action();
      addFlash("success", done);
      await load();
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setBusy(null);
      setDoomed(null);
    }
  }

  return (
    <ContentLayout
      header={
        <Header
          variant="h1"
          description="Deleted definitions, and the secrets of removed workloads that had no definition. Their names stay reserved until they are removed for good."
          actions={<Button iconName="refresh" onClick={load}>Refresh</Button>}
        >
          Deleted items
        </Header>
      }
    >
      <SpaceBetween size="m">
        <Flashbar items={flash} />
        <Table
          loading={loading}
          loadingText="Loading deleted items…"
          empty={<Box textAlign="center" color="inherit">Nothing has been deleted</Box>}
          columnDefinitions={[
            { id: "name", header: "Name", cell: (i) => i.name, sortingField: "name" },
            { id: "type", header: "Type", cell: (i) => (i.definition ? "Definition" : "Workload secrets") },
            { id: "secrets", header: "Secrets", cell: (i) => i.secrets?.join(", ") || "—" },
            { id: "age", header: "Deleted", cell: (i) => `${formatAge(i.deletedAt)} ago` },
            { id: "purge", header: "Removed for good", cell: (i) => (i.purgeAt ? `On or after ${date(i.purgeAt)}` : "Not scheduled") },
            {
              id: "actions",
              header: "",
              cell: (i) => (
                <SpaceBetween direction="horizontal" size="xs">
                  <Button variant="inline-link" loading={busy === i.name} onClick={() => act(i.name, () => api.restoreDeleted(i.name), `"${i.name}" restored`)}>
                    Restore
                  </Button>
                  {!i.purgeAt && <Button variant="inline-link" onClick={() => setDoomed(i)}>Delete</Button>}
                </SpaceBetween>
              ),
            },
          ]}
          items={items}
          header={<Header counter={`(${items.length})`}>Items</Header>}
        />
      </SpaceBetween>

      <Modal
        visible={!!doomed}
        onDismiss={() => setDoomed(null)}
        header="Delete for good"
        footer={
          <Box float="right">
            <SpaceBetween direction="horizontal" size="xs">
              <Button variant="link" onClick={() => setDoomed(null)}>Cancel</Button>
              <Button
                variant="primary"
                loading={!!doomed && busy === doomed.name}
                onClick={() => doomed && act(doomed.name, () => api.deleteDeleted(doomed.name), `"${doomed.name}" will be removed in 30 days`)}
              >
                Delete
              </Button>
            </SpaceBetween>
          </Box>
        }
      >
        {doomed && (
          <Box>
            <strong>{doomed.name}</strong> and its secrets will be removed 30 days from now. You can restore it
            until then.
          </Box>
        )}
      </Modal>
    </ContentLayout>
  );
}
