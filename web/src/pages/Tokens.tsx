import { useCallback, useEffect, useState } from "react";
import {
  Alert,
  Box,
  Button,
  ContentLayout,
  Flashbar,
  FlashbarProps,
  FormField,
  Header,
  Input,
  Modal,
  Select,
  SpaceBetween,
} from "@cloudscape-design/components";
import Table from "../components/SortedTable";
import { api, APIToken, CreatedAPIToken } from "../api";

function when(unix?: number, none = "—"): string {
  return unix ? new Date(unix * 1000).toLocaleDateString() : none;
}

export default function Tokens() {
  const [tokens, setTokens] = useState<APIToken[]>([]);
  const [loading, setLoading] = useState(true);
  const [flash, setFlash] = useState<FlashbarProps.MessageDefinition[]>([]);
  const [creating, setCreating] = useState(false);
  const [name, setName] = useState("");
  const [role, setRole] = useState<"admin" | "readonly">("admin");
  const [days, setDays] = useState("90");
  const [created, setCreated] = useState<CreatedAPIToken | null>(null);
  const [revoking, setRevoking] = useState<APIToken | null>(null);
  const [busy, setBusy] = useState(false);

  function addFlash(type: FlashbarProps.Type, msg: string) {
    const id = String(Date.now());
    setFlash((f) => [
      ...f,
      { type, content: msg, id, dismissible: true, onDismiss: () => setFlash((f) => f.filter((x) => x.id !== id)) },
    ]);
  }

  const load = useCallback(async () => {
    try {
      setTokens((await api.listTokens()) ?? []);
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => { load(); }, [load]);

  async function handleCreate() {
    const n = Number(days);
    if (!name.trim()) { addFlash("error", "A name is required"); return; }
    if (!Number.isInteger(n) || n < 0) { addFlash("error", "Expiry must be a whole number of days, or 0 for never"); return; }
    setBusy(true);
    try {
      const t = await api.createToken({ name: name.trim(), role, expires_days: n });
      setCreating(false);
      setName("");
      setCreated(t);
      load();
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setBusy(false);
    }
  }

  async function handleRevoke() {
    if (!revoking) return;
    setBusy(true);
    try {
      await api.revokeToken(revoking.id);
      addFlash("success", `Token ${revoking.name} revoked`);
      setRevoking(null);
      load();
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <ContentLayout
      notifications={<Flashbar items={flash} />}
      header={
        <Header
          variant="h1"
          description="Revocable tokens for ctl and automation. Sign in from a terminal with ctl login to get one; revoke it here or with ctl logout."
          actions={<Button iconName="refresh" onClick={load}>Refresh</Button>}
        >
          Tokens
        </Header>
      }
    >
      <Table
        loading={loading}
        loadingText="Loading tokens"
        header={<Header actions={<Button variant="primary" onClick={() => setCreating(true)}>Create token</Button>}>API tokens</Header>}
        items={tokens}
        empty={<Box textAlign="center" color="inherit">No tokens. The shared admin token keeps working; tokens made here or by ctl login can each be revoked on their own.</Box>}
        columnDefinitions={[
          { id: "name", header: "Name", cell: (t) => t.name + (t.current ? " (this session)" : "") },
          { id: "role", header: "Role", cell: (t) => t.role },
          { id: "owner", header: "Created by", cell: (t) => t.owner },
          { id: "created", header: "Created", cell: (t) => when(t.created_at) },
          { id: "expires", header: "Expires", cell: (t) => when(t.expires_at, "never") },
          { id: "id", header: "ID", cell: (t) => <Box variant="code">{t.id}</Box> },
          { id: "actions", header: "", cell: (t) => <Button onClick={() => setRevoking(t)}>Revoke</Button> },
        ]}
      />

      <Modal
        visible={creating}
        onDismiss={() => setCreating(false)}
        header="Create token"
        footer={
          <Box float="right">
            <SpaceBetween direction="horizontal" size="xs">
              <Button variant="link" onClick={() => setCreating(false)}>Cancel</Button>
              <Button variant="primary" loading={busy} onClick={handleCreate}>Create</Button>
            </SpaceBetween>
          </Box>
        }
      >
        <SpaceBetween size="m">
          <FormField label="Name" description="What it is for, for example ci-deploy or alice's laptop.">
            <Input value={name} onChange={(e) => setName(e.detail.value)} />
          </FormField>
          <FormField label="Role" description="Read-only tokens work with ctl's read commands only, not the web console API.">
            <Select
              selectedOption={{ value: role, label: role === "admin" ? "Admin" : "Read-only" }}
              onChange={(e) => setRole(e.detail.selectedOption.value as "admin" | "readonly")}
              options={[{ value: "admin", label: "Admin" }, { value: "readonly", label: "Read-only" }]}
            />
          </FormField>
          <FormField label="Expires after (days)" description="0 means never.">
            <Input type="number" value={days} onChange={(e) => setDays(e.detail.value)} />
          </FormField>
        </SpaceBetween>
      </Modal>

      <Modal
        visible={created !== null}
        onDismiss={() => setCreated(null)}
        header="Token created"
        footer={<Box float="right"><Button variant="primary" onClick={() => setCreated(null)}>Done</Button></Box>}
      >
        <SpaceBetween size="m">
          <Alert type="warning">Copy the token now. It is not shown again, and the cluster keeps only a hash of it.</Alert>
          <Box variant="code">{created?.token}</Box>
          <Button iconName="copy" onClick={() => created && navigator.clipboard?.writeText(created.token)}>Copy</Button>
        </SpaceBetween>
      </Modal>

      <Modal
        visible={revoking !== null}
        onDismiss={() => setRevoking(null)}
        header="Revoke token"
        footer={
          <Box float="right">
            <SpaceBetween direction="horizontal" size="xs">
              <Button variant="link" onClick={() => setRevoking(null)}>Cancel</Button>
              <Button variant="primary" loading={busy} onClick={handleRevoke}>Revoke</Button>
            </SpaceBetween>
          </Box>
        }
      >
        Revoke <strong>{revoking?.name}</strong>? Whatever uses it stops working at once.
        {revoking?.current && " This is the token this session is using, so you will be signed out."}
      </Modal>
    </ContentLayout>
  );
}
