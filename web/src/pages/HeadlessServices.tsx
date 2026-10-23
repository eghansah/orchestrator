import { useCallback, useEffect, useMemo, useState } from "react";
import {
  Alert,
  Box,
  Button,
  ContentLayout,
  Flashbar,
  FlashbarProps,
  Form,
  FormField,
  Header,
  Input,
  Modal,
  RadioGroup,
  Select,
  SpaceBetween,
  StatusIndicator,
} from "@cloudscape-design/components";
import Table from "../components/SortedTable";
import {
  api,
  HeadlessPreview,
  HeadlessRequest,
  HeadlessService,
  HeadlessSelection,
  HeadlessWorkloadOption,
} from "../api";

interface FormState {
  id?: string; // set when editing an existing alias
  name: string;
  workloadId: string;
  composeService: string;
  selection: HeadlessSelection;
  replicaIndex: number;
  ordinal: string;
  containerPort: string;
}

const emptyForm: FormState = {
  name: "",
  workloadId: "",
  composeService: "",
  selection: "group",
  replicaIndex: 0,
  ordinal: "1",
  containerPort: "",
};

function toRequest(f: FormState, workload?: HeadlessWorkloadOption): HeadlessRequest {
  const stack = workload?.kind === "stack";
  return {
    name: f.name.trim(),
    container_port: parseInt(f.containerPort, 10) || 0,
    target: {
      // Bound by kind and name, so the alias survives remove-and-redeploy.
      workload_kind: workload?.kind ?? "container",
      workload_name: workload?.name ?? "",
      selection: f.selection,
      replica_index: f.selection === "replica" ? f.replicaIndex : 0,
      compose_service: stack ? f.composeService : undefined,
      ordinal: stack && f.selection === "replica" ? parseInt(f.ordinal, 10) || 0 : undefined,
    },
  };
}

function availability(status: string, reason?: string) {
  return status === "available" ? (
    <StatusIndicator type="success">Available</StatusIndicator>
  ) : (
    <StatusIndicator type="stopped">Unavailable{reason ? ` — ${reason}` : ""}</StatusIndicator>
  );
}

export default function HeadlessServices() {
  const [items, setItems] = useState<HeadlessService[]>([]);
  const [targets, setTargets] = useState<HeadlessWorkloadOption[]>([]);
  const [loading, setLoading] = useState(true);
  const [flash, setFlash] = useState<FlashbarProps.MessageDefinition[]>([]);
  const [form, setForm] = useState<FormState | null>(null);
  const [preview, setPreview] = useState<HeadlessPreview | null>(null);
  const [saving, setSaving] = useState(false);
  const [deleting, setDeleting] = useState<HeadlessService | null>(null);

  function addFlash(type: FlashbarProps.Type, msg: string) {
    const id = String(Date.now());
    setFlash((f) => [
      ...f,
      { type, content: msg, id, dismissible: true, onDismiss: () => setFlash((f) => f.filter((x) => x.id !== id)) },
    ]);
  }

  const load = useCallback(async () => {
    try {
      setItems((await api.listHeadlessServices()) ?? []);
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    load();
    const id = setInterval(load, 5000);
    return () => clearInterval(id);
  }, [load]);

  const workload = useMemo(() => targets.find((t) => t.workload_id === form?.workloadId), [targets, form?.workloadId]);
  const replicated = (workload?.replicas.length ?? 0) > 1;

  // Re-resolve the target whenever the form changes so the preview shows
  // live endpoints before saving.
  useEffect(() => {
    if (!form || !form.workloadId) {
      setPreview(null);
      return;
    }
    let cancelled = false;
    const timer = setTimeout(async () => {
      try {
        const p = await api.previewHeadless(toRequest(form, workload), form.id);
        if (!cancelled) setPreview(p);
      } catch (e) {
        if (!cancelled) setPreview({ resolution: { target_label: "", endpoints: [], status: "unavailable" }, error: String(e) });
      }
    }, 250);
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
  }, [form, workload]);

  // binding, when editing, selects the option for the alias's bound workload
  // once the options have loaded (matched by kind and name, or legacy ID).
  async function openForm(initial: FormState, binding?: HeadlessService["target"]) {
    setPreview(null);
    setForm(initial);
    try {
      const options = (await api.headlessTargets()) ?? [];
      setTargets(options);
      if (binding) {
        const match = options.find((o) =>
          binding.workload_name
            ? o.kind === binding.workload_kind && o.name === binding.workload_name
            : o.workload_id === binding.workload_id
        );
        if (match) setForm((f) => (f ? { ...f, workloadId: match.workload_id } : f));
      }
    } catch (e) {
      addFlash("error", String(e));
    }
  }

  async function edit(hs: HeadlessService) {
    await openForm({
      id: hs.id,
      name: hs.name,
      workloadId: "",
      composeService: hs.target.compose_service ?? "",
      selection: hs.target.selection,
      replicaIndex: hs.target.replica_index,
      ordinal: String(hs.target.ordinal || 1),
      containerPort: String(hs.container_port),
    }, hs.target);
  }

  async function save() {
    if (!form) return;
    setSaving(true);
    try {
      const req = toRequest(form, workload);
      const res = form.id ? await api.updateHeadless(form.id, req) : await api.createHeadless(req);
      addFlash("success", `${form.id ? "Updated" : "Created"} headless service ${res.dns_name}`);
      setForm(null);
      load();
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setSaving(false);
    }
  }

  async function confirmDelete() {
    if (!deleting) return;
    try {
      await api.deleteHeadless(deleting.id);
      addFlash("success", `Deleted headless service ${deleting.dns_name}; its workloads were not changed`);
      load();
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setDeleting(null);
    }
  }

  const set = (patch: Partial<FormState>) => setForm((f) => (f ? { ...f, ...patch } : f));
  const dnsName = form?.name.trim() ? `${form.name.trim().toLowerCase()}.mesh` : "<name>.mesh";

  return (
    <ContentLayout
      header={
        <Header
          variant="h1"
          description="Persistent internal DNS aliases for selected mesh endpoints. Clients connect to the endpoints' mesh addresses on the container port directly (TCP or UDP); no port, virtual IP or proxy is allocated."
        >
          Headless Services
        </Header>
      }
    >
      <SpaceBetween size="l">
        <Flashbar items={flash} />
        <Table
          loading={loading}
          loadingText="Loading headless services"
          header={
            <Header
              counter={`(${items.length})`}
              actions={
                <Button variant="primary" onClick={() => openForm({ ...emptyForm })}>
                  Create headless service
                </Button>
              }
            >
              Headless Services
            </Header>
          }
          columnDefinitions={[
            { id: "name", header: "Name", cell: (h) => h.name },
            { id: "dns", header: "DNS Name", cell: (h) => <code>{h.dns_name}</code> },
            { id: "target", header: "Target", cell: (h) => h.target_label },
            { id: "selection", header: "Selection", cell: (h) => (h.target.selection === "group" ? "Replica group" : "Specific replica") },
            { id: "port", header: "Container Port", cell: (h) => h.container_port },
            {
              id: "endpoints",
              header: "Available Endpoints",
              cell: (h) => (h.endpoints.length ? h.endpoints.map((e) => e.ip).join(", ") : "—"),
            },
            { id: "status", header: "Status", cell: (h) => availability(h.status, h.reason) },
            {
              id: "actions",
              header: "",
              cell: (h) => (
                <SpaceBetween direction="horizontal" size="xs">
                  <Button variant="inline-link" onClick={() => edit(h)}>
                    Edit target
                  </Button>
                  <Button variant="inline-link" onClick={() => setDeleting(h)}>
                    Delete
                  </Button>
                </SpaceBetween>
              ),
            },
          ]}
          items={items}
          empty="No headless services"
        />
      </SpaceBetween>

      <Modal
        visible={form !== null}
        size="large"
        onDismiss={() => setForm(null)}
        header={form?.id ? "Edit headless service target" : "Create headless service"}
        footer={
          <Box float="right">
            <SpaceBetween direction="horizontal" size="xs">
              <Button variant="link" onClick={() => setForm(null)}>
                Cancel
              </Button>
              <Button variant="primary" loading={saving} disabled={!!preview?.error} onClick={save}>
                {form?.id ? "Save" : "Create"}
              </Button>
            </SpaceBetween>
          </Box>
        }
      >
        {form && (
          <Form>
            <SpaceBetween size="m">
              <FormField label="Name" description={`Resolves as ${dnsName}`} constraintText="A single DNS label, unique across mesh names">
                <Input value={form.name} onChange={(e) => set({ name: e.detail.value })} placeholder="payments-internal" />
              </FormField>
              <FormField
                label="Workload"
                description="The standalone workload or Compose stack, bound by kind and name: the alias reconnects when a workload of that name is redeployed"
              >
                <Select
                  selectedOption={workload ? { value: workload.workload_id, label: workload.name, description: workload.kind } : null}
                  onChange={(e) =>
                    set({ workloadId: e.detail.selectedOption.value ?? "", composeService: "", replicaIndex: 0, selection: "group" })
                  }
                  options={targets.map((t) => ({
                    value: t.workload_id,
                    label: t.name,
                    description: `${t.kind}${t.replicas.length > 1 ? `, ${t.replicas.length} replicas` : ""}`,
                  }))}
                  placeholder="Select a workload"
                  empty="No workloads"
                />
              </FormField>
              {workload?.kind === "stack" && (
                <FormField label="Compose service" description="One service only; unrelated services are never combined under an alias">
                  <Select
                    selectedOption={form.composeService ? { value: form.composeService, label: form.composeService } : null}
                    onChange={(e) => set({ composeService: e.detail.selectedOption.value ?? "" })}
                    options={(workload.compose_services ?? []).map((s) => ({ value: s, label: s }))}
                    placeholder="Select a service"
                  />
                </FormField>
              )}
              {workload && (
                <FormField label="Target">
                  <RadioGroup
                    value={form.selection}
                    onChange={(e) => set({ selection: e.detail.value as HeadlessSelection })}
                    items={[
                      { value: "group", label: "Replica group", description: "Every eligible instance, as the workload scales" },
                      { value: "replica", label: "Specific replica", description: "Exactly one logical instance; never redirected to another" },
                    ]}
                  />
                </FormField>
              )}
              {workload && form.selection === "replica" && replicated && (
                <FormField label={workload.kind === "stack" ? "Stack replica" : "Replica"}>
                  <Select
                    selectedOption={(() => {
                      const r = workload.replicas.find((x) => x.index === form.replicaIndex);
                      return r ? { value: String(r.index), label: r.name } : null;
                    })()}
                    onChange={(e) => set({ replicaIndex: parseInt(e.detail.selectedOption.value ?? "0", 10) })}
                    options={workload.replicas.map((r) => ({
                      value: String(r.index),
                      label: r.name,
                      description: `index ${r.index} · ${r.node_id || "unscheduled"} · ${r.phase}`,
                    }))}
                  />
                </FormField>
              )}
              {workload?.kind === "stack" && form.selection === "replica" && (
                <FormField label="Service instance ordinal" description="Compose container number within the stack instance, starting at 1">
                  <Input type="number" value={form.ordinal} onChange={(e) => set({ ordinal: e.detail.value })} />
                </FormField>
              )}
              <FormField label="Container port" description="Endpoint metadata for clients; creates no listener and translates no port">
                <Input type="number" value={form.containerPort} onChange={(e) => set({ containerPort: e.detail.value })} placeholder="8080" />
              </FormField>

              {preview && (
                <SpaceBetween size="s">
                  {preview.error && <Alert type="error">{preview.error}</Alert>}
                  <Box variant="awsui-key-label">Target preview</Box>
                  <Box>
                    {preview.resolution.target_label} — {availability(preview.resolution.status, preview.resolution.reason)}
                  </Box>
                  {preview.connection && (
                    <Box>
                      Connect to <code>{preview.connection}</code>
                    </Box>
                  )}
                  {preview.resolution.endpoints.length > 0 && (
                    <Table
                      variant="embedded"
                      items={preview.resolution.endpoints}
                      getName={(e) => e.ip}
                      columnDefinitions={[
                        { id: "ip", header: "Mesh IP", cell: (e) => e.ip },
                        { id: "container", header: "Container", cell: (e) => e.container },
                        { id: "node", header: "Node", cell: (e) => e.node_id },
                        { id: "status", header: "Status", cell: (e) => e.status },
                      ]}
                    />
                  )}
                  {preview.resolution.status !== "available" && (
                    <Box color="text-body-secondary">A valid target can be saved while nothing is running; the alias answers with no addresses until an instance is eligible.</Box>
                  )}
                </SpaceBetween>
              )}
            </SpaceBetween>
          </Form>
        )}
      </Modal>

      <Modal
        visible={deleting !== null}
        onDismiss={() => setDeleting(null)}
        header="Delete headless service"
        footer={
          <Box float="right">
            <SpaceBetween direction="horizontal" size="xs">
              <Button variant="link" onClick={() => setDeleting(null)}>
                Cancel
              </Button>
              <Button variant="primary" onClick={confirmDelete}>
                Delete
              </Button>
            </SpaceBetween>
          </Box>
        }
      >
        Delete the alias <strong>{deleting?.dns_name}</strong>? Clients using it stop resolving it. The workloads it points at are not changed.
      </Modal>
    </ContentLayout>
  );
}
