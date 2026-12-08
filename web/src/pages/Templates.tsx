import { ChangeEvent, useEffect, useRef, useState } from "react";
import Alert from "@cloudscape-design/components/alert";
import Box from "@cloudscape-design/components/box";
import Button from "@cloudscape-design/components/button";
import Checkbox from "@cloudscape-design/components/checkbox";
import ContentLayout from "@cloudscape-design/components/content-layout";
import Flashbar, { FlashbarProps } from "@cloudscape-design/components/flashbar";
import FormField from "@cloudscape-design/components/form-field";
import Header from "@cloudscape-design/components/header";
import Input from "@cloudscape-design/components/input";
import Link from "@cloudscape-design/components/link";
import Modal from "@cloudscape-design/components/modal";
import Select from "@cloudscape-design/components/select";
import SpaceBetween from "@cloudscape-design/components/space-between";
import Table from "../components/SortedTable";
import WorkloadSecrets, { emptySecretForm, saveSecretValues, toDeclarations, toSecretForm } from "../components/WorkloadSecrets";
import Textarea from "@cloudscape-design/components/textarea";
import { ClusterState, CreateTemplateRequest, Volume, WorkloadTemplate, api, formatAge } from "../api";
import {
  MountEntry,
  ConfigMountEntry,
  RefEntry,
  SecretVolumeEntry,
  entriesToMounts,
  entriesToConfigMounts,
  entriesToConfigVolumes,
  entriesToRefs,
  entriesToSecretVolumes,
  mountsToEntries,
  configMountsToEntries,
  refsToEntries,
  validateMountEntries,
  volumesToSecretEntries,
  volumesToConfigEntries,
  validateConfigMountEntries,
} from "../workloadRefs";

interface Props {
  state: ClusterState | null;
  loading: boolean;
  error: string | null;
  refetch: () => void;
  onNavigate: (page: string) => void;
}

const KIND_OPTIONS = [
  { value: "stack", label: "Compose stack" },
  { value: "container", label: "Container" },
];

const emptyForm = (): CreateTemplateRequest => ({ name: "", description: "", kind: "stack", replicas: 1, compose_yaml: "", image: "", insecure_registry: false });


// Phases that mean a deployed workload is still live; in any of these the
// template's Deploy button becomes Redeploy (which replaces the workload).
const ACTIVE_PHASES = new Set(["pending", "scheduled", "running"]);

export default function Templates({ state, loading, error, refetch, onNavigate }: Props) {
  // A template's deployed workload carries the template's name. Map name →
  // whether a live workload exists, so each row can pick Deploy vs Redeploy.
  const deployedNames = new Set(
    (state?.workloads ?? [])
      .filter((wl) => ACTIVE_PHASES.has(wl.phase))
      .map((wl) => wl.name),
  );
  const [templates, setTemplates] = useState<WorkloadTemplate[]>([]);
  const [listLoading, setListLoading] = useState(true);
  const [flash, setFlash] = useState<FlashbarProps.MessageDefinition[]>([]);

  const [showNew, setShowNew] = useState(false);
  const [editTarget, setEditTarget] = useState<WorkloadTemplate | null>(null);
  const [form, setForm] = useState<CreateTemplateRequest>(emptyForm());
  const [secretRefRows, setSecretRefRows] = useState<RefEntry[]>([]);
  const [configRefRows, setConfigRefRows] = useState<RefEntry[]>([]);
  const [secretMountRows, setSecretMountRows] = useState<MountEntry[]>([]);
  const [configMountRows, setConfigMountRows] = useState<ConfigMountEntry[]>([]);
  const [containerSecretVolumeRows, setContainerSecretVolumeRows] = useState<SecretVolumeEntry[]>([]);
  const [containerConfigVolumeRows, setContainerConfigVolumeRows] = useState<SecretVolumeEntry[]>([]);
  const [otherVolumes, setOtherVolumes] = useState<Volume[]>([]); // non-secret volumes preserved from the loaded template
  const [saving, setSaving] = useState(false);
  const [secrets, setSecrets] = useState(emptySecretForm());
  const [saveError, setSaveError] = useState<string | null>(null);

  const [deleteTarget, setDeleteTarget] = useState<WorkloadTemplate | null>(null);
  const [deleting, setDeleting] = useState(false);
  const [deploying, setDeploying] = useState<string | null>(null);
  const [exporting, setExporting] = useState<string | null>(null);
  const [importing, setImporting] = useState(false);
  const importFileInputRef = useRef<HTMLInputElement>(null);

  function addFlash(type: FlashbarProps.Type, msg: string) {
    const id = String(Date.now());
    setFlash((f) => [...f, { type, content: msg, id, dismissible: true, onDismiss: () => setFlash((f) => f.filter((x) => x.id !== id)) }]);
  }

  async function loadTemplates() {
    setListLoading(true);
    try {
      setTemplates(await api.listTemplates());
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setListLoading(false);
    }
  }

  useEffect(() => { loadTemplates(); }, []);

  function openNew() {
    setForm(emptyForm());
    setSecretRefRows([]);
    setConfigRefRows([]);
    setSecretMountRows([]);
    setConfigMountRows([]);
    setContainerSecretVolumeRows([]);
    setContainerConfigVolumeRows([]);
    setOtherVolumes([]);
    setSecrets(emptySecretForm());
    setSaveError(null);
    setEditTarget(null);
    setShowNew(true);
  }

  function openEdit(t: WorkloadTemplate) {
    setForm({
      name: t.name,
      description: t.description,
      kind: t.kind,
      replicas: t.replicas ?? 1,
      compose_yaml: t.compose_yaml ?? "",
      image: t.image ?? "",
      insecure_registry: t.insecure_registry ?? false,
    });
    setSecrets(toSecretForm(t));
    setSaveError(null);
    setSecretRefRows(refsToEntries(t.secret_refs));
    setConfigRefRows(refsToEntries(t.config_refs));
    setSecretMountRows(mountsToEntries(t.secret_mounts));
    setConfigMountRows(configMountsToEntries(t.config_mounts));
    setContainerSecretVolumeRows(volumesToSecretEntries(t.volumes));
    setContainerConfigVolumeRows(volumesToConfigEntries(t.volumes));
    setOtherVolumes((t.volumes ?? []).filter((v) => v.type !== "secret" && v.type !== "config"));
    setEditTarget(t);
    setShowNew(true);
  }

  async function handleSave() {
    if (!form.name) { setSaveError("Name is required"); return; }
    if (!Number.isInteger(form.replicas) || (form.replicas ?? 0) < 1) { setSaveError("Replicas must be at least 1"); return; }
    if (isStack) {
      const mountErr = validateMountEntries(secretMountRows);
      if (mountErr) { setSaveError(mountErr); return; }
      const configMountErr = validateConfigMountEntries(configMountRows);
      if (configMountErr) { setSaveError(configMountErr); return; }
    }
    const payload: CreateTemplateRequest = {
      ...form,
      secret_refs: entriesToRefs(secretRefRows),
      config_refs: entriesToRefs(configRefRows),
      secret_mounts: isStack ? entriesToMounts(secretMountRows) : undefined,
      config_mounts: isStack ? entriesToConfigMounts(configMountRows) : undefined,
      ...toDeclarations(secrets, isStack),
      volumes: isStack ? undefined : entriesToConfigVolumes(containerConfigVolumeRows, entriesToSecretVolumes(containerSecretVolumeRows, otherVolumes) ?? []),
    };
    setSaving(true);
    setSaveError(null);
    try {
      let saved: WorkloadTemplate;
      if (editTarget) {
        saved = await api.updateTemplate(editTarget.id, payload);
        setTemplates((ts) => ts.map((t) => (t.id === editTarget.id ? saved : t)));
      } else {
        saved = await api.createTemplate(payload);
        setTemplates((ts) => [...ts, saved]);
        setEditTarget(saved); // a retry below must update, not create again
      }
      try {
        await saveSecretValues(saved.name, secrets, isStack);
      } catch (e) {
        setSaveError(`The definition was saved, but not every secret value: ${String(e)}`);
        return;
      }
      addFlash("success", `Definition "${saved.name}" ${editTarget ? "updated" : "created"}`);
      setShowNew(false);
    } catch (e) {
      setSaveError(String(e));
    } finally {
      setSaving(false);
    }
  }

  async function handleDelete() {
    if (!deleteTarget) return;
    setDeleting(true);
    try {
      await api.deleteTemplate(deleteTarget.id);
      setTemplates((ts) => ts.filter((t) => t.id !== deleteTarget.id));
      addFlash("success", `Definition "${deleteTarget.name}" moved to Deleted items`);
      setDeleteTarget(null);
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setDeleting(false);
    }
  }

  async function handleDeploy(t: WorkloadTemplate) {
    const redeploy = deployedNames.has(t.name);
    setDeploying(t.id);
    try {
      const res = await api.deployTemplate(t.id);
      if (!res.accepted) {
        addFlash("error", `${redeploy ? "Redeploy" : "Deploy"} rejected: ${res.reason ?? "unknown"}`);
      } else {
        addFlash("success", `${redeploy ? "Redeploy accepted" : "Deploy accepted"} for workload ${res.workload_id}`);
        refetch();
      }
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setDeploying(null);
    }
  }

  async function handleExportTemplate(t: WorkloadTemplate) {
    setExporting(t.id);
    try {
      const blob = await api.exportTemplate(t.id);
      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url;
      a.download = `template-${t.name}.yaml`;
      a.click();
      URL.revokeObjectURL(url);
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setExporting(null);
    }
  }

  async function handleImportFile(e: ChangeEvent<HTMLInputElement>) {
    const file = e.target.files?.[0];
    e.target.value = ""; // allow re-selecting the same file next time
    if (!file) return;
    setImporting(true);
    try {
      const text = await file.text();
      const created = await api.importTemplate(text, false);
      setTemplates((ts) => [...ts, created]);
      addFlash("success", `Definition "${created.name}" imported`);
    } catch (err) {
      addFlash("error", String(err));
    } finally {
      setImporting(false);
    }
  }

  const isStack = form.kind === "stack";

  return (
    <ContentLayout
      header={
        <Header
          variant="h1"
          description={
            <>
              Reusable container/stack definitions that can reference Secrets and Config values.{" "}
              <Link
                onFollow={(e) => {
                  e.preventDefault();
                  onNavigate("docs-templates-secrets-config");
                }}
              >
                How to use Secrets and Config in definitions
              </Link>
            </>
          }
          actions={
            <SpaceBetween direction="horizontal" size="xs">
              <Button iconName="refresh" onClick={() => { refetch(); loadTemplates(); }}>Refresh</Button>
              <Button iconName="upload" loading={importing} onClick={() => importFileInputRef.current?.click()}>
                Import from file
              </Button>
              <input
                ref={importFileInputRef}
                type="file"
                accept=".yaml,.yml"
                style={{ display: "none" }}
                onChange={handleImportFile}
              />
              <Button variant="primary" iconName="add-plus" onClick={openNew}>New definition</Button>
            </SpaceBetween>
          }
        >
          Definitions
        </Header>
      }
    >
      <SpaceBetween size="m">
        {error && <Alert type="error">{error}</Alert>}
        <Flashbar items={flash} />

        <Table
          loading={listLoading || loading}
          loadingText="Loading definitions…"
          empty={<Box textAlign="center" color="inherit">No definitions saved yet</Box>}
          columnDefinitions={[
            { id: "name",        header: "Name",        cell: (t) => t.name,        sortingField: "name" },
            { id: "kind",        header: "Kind",        cell: (t) => t.kind },
            { id: "description", header: "Description", cell: (t) => t.description || "—" },
            { id: "age",         header: "Age",         cell: (t) => formatAge(t.created_at) },
            {
              id: "actions",
              header: "",
              cell: (t) => (
                <SpaceBetween direction="horizontal" size="xs">
                  <Button
                    variant="inline-link"
                    loading={deploying === t.id}
                    onClick={() => handleDeploy(t)}
                  >
                    {deployedNames.has(t.name) ? "Redeploy" : "Deploy"}
                  </Button>
                  <Button variant="inline-link" onClick={() => openEdit(t)}>Edit</Button>
                  <Button variant="inline-link" loading={exporting === t.id} onClick={() => handleExportTemplate(t)}>Export</Button>
                  <Button variant="inline-link" onClick={() => setDeleteTarget(t)}>Delete</Button>
                </SpaceBetween>
              ),
            },
          ]}
          items={templates}
          header={<Header counter={`(${templates.length})`}>Saved definitions</Header>}
        />
      </SpaceBetween>

      {/* ── New / Edit modal ─────────────────────────────────────────────── */}
      <Modal
        visible={showNew}
        onDismiss={() => setShowNew(false)}
        header={editTarget ? `Edit definition — ${editTarget.name}` : "New definition"}
        size="large"
        footer={
          <Box float="right">
            <SpaceBetween direction="horizontal" size="xs">
              <Button variant="link" onClick={() => setShowNew(false)}>Cancel</Button>
              <Button variant="primary" loading={saving} onClick={handleSave}>
                {editTarget ? "Save changes" : "Create definition"}
              </Button>
            </SpaceBetween>
          </Box>
        }
      >
        <SpaceBetween size="m">
          <FormField label="Name">
            <Input value={form.name} onChange={(e) => setForm((f) => ({ ...f, name: e.detail.value }))} />
          </FormField>
          <FormField label="Description" constraintText="Optional">
            <Input value={form.description ?? ""} onChange={(e) => setForm((f) => ({ ...f, description: e.detail.value }))} />
          </FormField>
          <FormField label="Kind">
            <Select
              options={KIND_OPTIONS}
              selectedOption={KIND_OPTIONS.find((o) => o.value === form.kind) ?? KIND_OPTIONS[0]}
              onChange={(e) => setForm((f) => ({ ...f, kind: (e.detail.selectedOption.value ?? "stack") as "stack" | "container" }))}
              disabled={!!editTarget}
            />
          </FormField>
          <FormField label="Replicas" description="Each replica runs on a different healthy node. Redeploys roll one replica at a time when the count stays above one.">
            <Input type="number" value={String(form.replicas ?? 1)} onChange={(e) => setForm((f) => ({ ...f, replicas: Number(e.detail.value) }))} />
          </FormField>
          {isStack ? (
            <SpaceBetween size="m">
            <FormField label="Compose YAML">
              <Textarea
                rows={16}
                value={form.compose_yaml ?? ""}
                onChange={(e) => setForm((f) => ({ ...f, compose_yaml: e.detail.value }))}
              />
            </FormField>
            </SpaceBetween>
          ) : (
            <SpaceBetween size="m">
            <FormField label="Image">
              <Input value={form.image ?? ""} onChange={(e) => setForm((f) => ({ ...f, image: e.detail.value }))} placeholder="nginx:latest" />
            </FormField>
            </SpaceBetween>
          )}
          <FormField
            label="Secret refs"
            description="Inject a secret as an env var: ENV_VAR → secret name (resolved from OpenBao at deploy time)"
          >
            <SpaceBetween size="xs">
              {secretRefRows.map((row, i) => (
                <SpaceBetween key={i} direction="horizontal" size="xs">
                  <Input
                    value={row.envVar}
                    onChange={(e) => setSecretRefRows((rows) => rows.map((r, j) => (j === i ? { ...r, envVar: e.detail.value } : r)))}
                    placeholder="ENV_VAR"
                  />
                  <Input
                    value={row.name}
                    onChange={(e) => setSecretRefRows((rows) => rows.map((r, j) => (j === i ? { ...r, name: e.detail.value } : r)))}
                    placeholder="secret_name"
                  />
                  <Button iconName="close" variant="icon" onClick={() => setSecretRefRows((rows) => rows.filter((_, j) => j !== i))} />
                </SpaceBetween>
              ))}
              <Button iconName="add-plus" onClick={() => setSecretRefRows((rows) => [...rows, { envVar: "", name: "" }])}>
                Add secret ref
              </Button>
            </SpaceBetween>
          </FormField>
          <FormField
            label="Config refs"
            description="Inject a shared config value as an env var: ENV_VAR → config value name (plaintext, resolved at deploy time)"
          >
            <SpaceBetween size="xs">
              {configRefRows.map((row, i) => (
                <SpaceBetween key={i} direction="horizontal" size="xs">
                  <Input
                    value={row.envVar}
                    onChange={(e) => setConfigRefRows((rows) => rows.map((r, j) => (j === i ? { ...r, envVar: e.detail.value } : r)))}
                    placeholder="ENV_VAR"
                  />
                  <Input
                    value={row.name}
                    onChange={(e) => setConfigRefRows((rows) => rows.map((r, j) => (j === i ? { ...r, name: e.detail.value } : r)))}
                    placeholder="config_value_name"
                  />
                  <Button iconName="close" variant="icon" onClick={() => setConfigRefRows((rows) => rows.filter((_, j) => j !== i))} />
                </SpaceBetween>
              ))}
              <Button iconName="add-plus" onClick={() => setConfigRefRows((rows) => [...rows, { envVar: "", name: "" }])}>
                Add config ref
              </Button>
            </SpaceBetween>
          </FormField>
          {isStack ? (
            <SpaceBetween size="m">
            <FormField
              label="Secret mounts"
              description="Mount a secret as a file: service → secret name → target path (default /run/secrets/<secret name>), resolved onto a tmpfs-backed staging dir at deploy time. Service is the service name as it appears under services: in the Compose YAML above (e.g. web) — the container the secret file gets mounted into."
            >
              <SpaceBetween size="xs">
                {secretMountRows.map((row, i) => (
                  <SpaceBetween key={i} direction="horizontal" size="xs">
                    <Input
                      value={row.service}
                      onChange={(e) => setSecretMountRows((rows) => rows.map((r, j) => (j === i ? { ...r, service: e.detail.value } : r)))}
                      placeholder="service name, e.g. web"
                    />
                    <Input
                      value={row.secretName}
                      onChange={(e) => setSecretMountRows((rows) => rows.map((r, j) => (j === i ? { ...r, secretName: e.detail.value } : r)))}
                      placeholder="secret_name"
                    />
                    <Input
                      value={row.target}
                      onChange={(e) => setSecretMountRows((rows) => rows.map((r, j) => (j === i ? { ...r, target: e.detail.value } : r)))}
                      placeholder="/run/secrets/secret_name"
                    />
                    <Input
                      value={row.mode}
                      onChange={(e) => setSecretMountRows((rows) => rows.map((r, j) => (j === i ? { ...r, mode: e.detail.value } : r)))}
                      placeholder="0400"
                    />
                    <Button iconName="close" variant="icon" onClick={() => setSecretMountRows((rows) => rows.filter((_, j) => j !== i))} />
                  </SpaceBetween>
                ))}
                <Button iconName="add-plus" onClick={() => setSecretMountRows((rows) => [...rows, { service: "", secretName: "", target: "", mode: "" }])}>
                  Add secret mount
                </Button>
              </SpaceBetween>
            </FormField>
            <FormField label="Config file mounts" description="Mount a shared config value as a read-only file in a Compose service. Defaults to /run/configs/<config name>; mode defaults to 0400.">
              <SpaceBetween size="xs">
                {configMountRows.map((row, i) => (
                  <SpaceBetween key={i} direction="horizontal" size="xs">
                    <Input value={row.service} onChange={(e) => setConfigMountRows((rows) => rows.map((r, j) => j === i ? { ...r, service: e.detail.value } : r))} placeholder="service name" />
                    <Input value={row.configName} onChange={(e) => setConfigMountRows((rows) => rows.map((r, j) => j === i ? { ...r, configName: e.detail.value } : r))} placeholder="config_value_name" />
                    <Input value={row.target} onChange={(e) => setConfigMountRows((rows) => rows.map((r, j) => j === i ? { ...r, target: e.detail.value } : r))} placeholder="/etc/app/config.yaml" />
                    <Input value={row.mode} onChange={(e) => setConfigMountRows((rows) => rows.map((r, j) => j === i ? { ...r, mode: e.detail.value } : r))} placeholder="0400" />
                    <Button iconName="close" variant="icon" onClick={() => setConfigMountRows((rows) => rows.filter((_, j) => j !== i))} />
                  </SpaceBetween>
                ))}
                <Button iconName="add-plus" onClick={() => setConfigMountRows((rows) => [...rows, { service: "", configName: "", target: "", mode: "" }])}>Add config file mount</Button>
              </SpaceBetween>
            </FormField>
            </SpaceBetween>
          ) : (
            <SpaceBetween size="m">
            <FormField
              label="Secret file mounts"
              description="Mount a secret as a file at /run/secrets/<secret name> (or a custom target) inside the container, resolved onto a tmpfs-backed staging dir at deploy time. Mode defaults to 0400."
            >
              <SpaceBetween size="xs">
                {containerSecretVolumeRows.map((row, i) => (
                  <SpaceBetween key={i} direction="horizontal" size="xs">
                    <Input
                      value={row.secretName}
                      onChange={(e) => setContainerSecretVolumeRows((rows) => rows.map((r, j) => (j === i ? { ...r, secretName: e.detail.value } : r)))}
                      placeholder="secret_name"
                    />
                    <Input
                      value={row.target}
                      onChange={(e) => setContainerSecretVolumeRows((rows) => rows.map((r, j) => (j === i ? { ...r, target: e.detail.value } : r)))}
                      placeholder="/run/secrets/secret_name"
                    />
                    <Input
                      value={row.mode}
                      onChange={(e) => setContainerSecretVolumeRows((rows) => rows.map((r, j) => (j === i ? { ...r, mode: e.detail.value } : r)))}
                      placeholder="0400"
                    />
                    <Button iconName="close" variant="icon" onClick={() => setContainerSecretVolumeRows((rows) => rows.filter((_, j) => j !== i))} />
                  </SpaceBetween>
                ))}
                <Button iconName="add-plus" onClick={() => setContainerSecretVolumeRows((rows) => [...rows, { secretName: "", target: "", mode: "" }])}>
                  Add secret file mount
                </Button>
              </SpaceBetween>
            </FormField>
            <FormField label="Config file mounts" description="Mount shared config values as read-only files. Defaults to /run/configs/<config name>; mode defaults to 0400.">
              <SpaceBetween size="xs">
                {containerConfigVolumeRows.map((row, i) => (
                  <SpaceBetween key={i} direction="horizontal" size="xs">
                    <Input value={row.secretName} onChange={(e) => setContainerConfigVolumeRows((rows) => rows.map((r, j) => j === i ? { ...r, secretName: e.detail.value } : r))} placeholder="config_value_name" />
                    <Input value={row.target} onChange={(e) => setContainerConfigVolumeRows((rows) => rows.map((r, j) => j === i ? { ...r, target: e.detail.value } : r))} placeholder="/etc/app/config.yaml" />
                    <Input value={row.mode} onChange={(e) => setContainerConfigVolumeRows((rows) => rows.map((r, j) => j === i ? { ...r, mode: e.detail.value } : r))} placeholder="0400" />
                    <Button iconName="close" variant="icon" onClick={() => setContainerConfigVolumeRows((rows) => rows.filter((_, j) => j !== i))} />
                  </SpaceBetween>
                ))}
                <Button iconName="add-plus" onClick={() => setContainerConfigVolumeRows((rows) => [...rows, { secretName: "", target: "", mode: "" }])}>Add config file mount</Button>
              </SpaceBetween>
            </FormField>
            </SpaceBetween>
          )}
          <WorkloadSecrets workload={form.name} isStack={isStack} form={secrets} onChange={setSecrets} />
          <Checkbox
            checked={form.insecure_registry ?? false}
            onChange={(e) => setForm((f) => ({ ...f, insecure_registry: e.detail.checked }))}
          >
            Insecure registry
            <Box variant="small" color="text-body-secondary">
              Allow pulling from a plain-HTTP or self-signed registry (passes --insecure-registry to nerdctl)
            </Box>
          </Checkbox>
          {saveError && <Alert type="error">{saveError}</Alert>}
        </SpaceBetween>
      </Modal>

      {/* ── Delete confirmation ──────────────────────────────────────────── */}
      <Modal
        visible={!!deleteTarget}
        onDismiss={() => setDeleteTarget(null)}
        header="Delete definition"
        footer={
          <Box float="right">
            <SpaceBetween direction="horizontal" size="xs">
              <Button variant="link" onClick={() => setDeleteTarget(null)}>Cancel</Button>
              <Button variant="primary" loading={deleting} onClick={handleDelete}>Delete</Button>
            </SpaceBetween>
          </Box>
        }
      >
        {deleteTarget && (
          <Box>
            Move definition <strong>{deleteTarget.name}</strong> to Deleted items? Its name stays reserved, and
            you can restore it from the Deleted items page.
          </Box>
        )}
      </Modal>
    </ContentLayout>
  );
}
