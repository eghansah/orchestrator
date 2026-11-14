import { useCallback, useEffect, useState } from "react";
import {
  Button,
  ContentLayout,
  Flashbar,
  FlashbarProps,
  Form,
  FormField,
  Header,
  Input,
  Modal,
  Select,
  SelectProps,
  SpaceBetween,
} from "@cloudscape-design/components";
import Table from "../components/SortedTable";

import { api, IngressRule, Domain } from "../api";
import { formatAge } from "../api";

interface Props {
  onNavigate: (page: string) => void;
}

export default function Ingress({ onNavigate }: Props) {
  const [rules, setRules] = useState<IngressRule[]>([]);
  const [domains, setDomains] = useState<Domain[]>([]);
  const [loading, setLoading] = useState(true);
  const [flash, setFlash] = useState<FlashbarProps.MessageDefinition[]>([]);
  const [creating, setCreating] = useState(false);
  const [createForm, setCreateForm] = useState({
    name: "",
    domain_id: "",
    path_prefix: "/",
    container_fqdn: "",
    container_port: "",
    response_timeout_seconds: "",
  });
  const [selected, setSelected] = useState<IngressRule[]>([]);

  const load = useCallback(async () => {
    try {
      const [rulesData, domainsData] = await Promise.all([
        api.listIngress(),
        api.listDomains(),
      ]);
      setRules(rulesData ?? []);
      setDomains(domainsData ?? []);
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

  function addFlash(type: FlashbarProps.Type, msg: string) {
    const id = String(Date.now());
    setFlash((f) => [
      ...f,
      { type, content: msg, id, dismissible: true, onDismiss: () => setFlash((f) => f.filter((x) => x.id !== id)) },
    ]);
  }

  async function handleCreate() {
    const port = parseInt(createForm.container_port, 10);
    const timeout = createForm.response_timeout_seconds.trim() === "" ? 0 : Number(createForm.response_timeout_seconds);
    if (!createForm.domain_id) {
      addFlash("error", "A domain is required");
      return;
    }
    if (!createForm.container_fqdn) {
      addFlash("error", "A container FQDN is required");
      return;
    }
    if (isNaN(port) || port <= 0) {
      addFlash("error", "A valid container port is required");
      return;
    }
    if (!Number.isInteger(timeout) || timeout < 0 || timeout > 86400) {
      addFlash("error", "Response timeout must be a whole number from 0 to 86400 seconds; 0 or blank uses the 30-second default");
      return;
    }
    try {
      const resp = await api.createIngress({
        name: createForm.name,
        domain_id: createForm.domain_id,
        path_prefix: createForm.path_prefix || "/",
        container_fqdn: createForm.container_fqdn,
        container_port: port,
        response_timeout_seconds: timeout,
      });
      if (!resp.accepted) {
        addFlash("error", "rejected");
      } else {
        addFlash("success", `Ingress rule ${resp.rule_id} created (system port ${resp.system_port})`);
        setCreating(false);
        setCreateForm({ name: "", domain_id: "", path_prefix: "/", container_fqdn: "", container_port: "", response_timeout_seconds: "" });
        load();
      }
    } catch (e) {
      addFlash("error", String(e));
    }
  }

  async function handleDelete() {
    for (const rule of selected) {
      try {
        await api.deleteIngress(rule.id);
        addFlash("success", `Deleted ${rule.id}`);
      } catch (e) {
        addFlash("error", String(e));
      }
    }
    setSelected([]);
    load();
  }

  const domainOptions: SelectProps.Option[] = domains.map((d) => ({
    value: d.id,
    label: d.name,
    disabled: !d.enabled,
    description: d.enabled ? undefined : "disabled",
  }));

  const selectedDomainOption =
    domainOptions.find((o) => o.value === createForm.domain_id) ?? null;

  const domainNameById = (id: string) =>
    domains.find((d) => d.id === id)?.name ?? id;

  return (
    <ContentLayout
      notifications={<Flashbar items={flash} />}
      header={
        <Header
          variant="h1"
          description="HTTP/HTTPS routing rules that direct inbound web traffic to workloads by domain and URL path prefix. Internally, ingressd drives an HAProxy frontend that matches the Host header and path, then forwards to the workload through its system port. Longest path prefix wins. Give a rule a Name to also reach it internally at <name>.svc.local."
          actions={<Button iconName="refresh" onClick={load}>Refresh</Button>}
        >
          Ingress
        </Header>
      }
    >
      <Table
        loading={loading}
        loadingText="Loading ingress rules"
        header={
          <Header
            actions={
              <SpaceBetween direction="horizontal" size="xs">
                <Button disabled={selected.length === 0} onClick={handleDelete}>
                  Delete
                </Button>
                <Button variant="primary" onClick={() => setCreating(true)}>
                  Create ingress rule
                </Button>
              </SpaceBetween>
            }
          >
            Ingress rules
          </Header>
        }
        selectionType="multi"
        selectedItems={selected}
        onSelectionChange={(e) => setSelected(e.detail.selectedItems)}
        trackBy="id"
        columnDefinitions={[
          { id: "id", header: "ID", cell: (r) => r.id },
          {
            id: "domain",
            header: "Domain",
            cell: (r) => (
              <Button variant="inline-link" onClick={() => onNavigate("ingress-" + r.id)}>
                {domainNameById(r.domain_id) || r.host || r.id}
              </Button>
            ),
          },
          { id: "path", header: "Path", cell: (r) => r.path_prefix || "/" },
          { id: "container_fqdn", header: "Container FQDN", cell: (r) => r.container_fqdn },
          { id: "container_port", header: "Container port", cell: (r) => r.container_port },
          { id: "system_port", header: "System port", cell: (r) => r.system_port },
          { id: "response_timeout", header: "Response timeout", cell: (r) => `${r.response_timeout_seconds || 30}s` },
          { id: "dns", header: "DNS", cell: (r) => (r.name ? `${r.name}.svc.local` : "—") },
          { id: "age", header: "Age", cell: (r) => formatAge(r.created_at) },
        ]}
        items={rules}
        getName={(r) => `${r.host} ${r.path_prefix || "/"}`}
        empty="No ingress rules"
      />

      <Modal
        visible={creating}
        onDismiss={() => setCreating(false)}
        header="Create ingress rule"
        footer={
          <SpaceBetween direction="horizontal" size="xs">
            <Button variant="link" onClick={() => setCreating(false)}>
              Cancel
            </Button>
            <Button variant="primary" onClick={handleCreate}>
              Create
            </Button>
          </SpaceBetween>
        }
      >
        <Form>
          <SpaceBetween size="m">
            <FormField
              label="Name"
              description="Optional short DNS label, e.g. api — resolves at <name>.svc.local (shares the same namespace as NodePorts)"
            >
              <Input
                value={createForm.name}
                onChange={(e) => setCreateForm((f) => ({ ...f, name: e.detail.value }))}
                placeholder="api"
              />
            </FormField>
            <FormField
              label="Domain"
              description="The registered domain this rule will match on"
              constraintText="Required"
            >
              <Select
                filteringType="auto"
                options={domainOptions}
                selectedOption={selectedDomainOption}
                onChange={(e) =>
                  setCreateForm((f) => ({ ...f, domain_id: e.detail.selectedOption.value ?? "" }))
                }
                placeholder="Select a domain"
                empty="No domains registered — create one in the Domains page first"
              />
            </FormField>
            <FormField label="Path prefix" description="URL path prefix to match">
              <Input
                value={createForm.path_prefix}
                onChange={(e) => setCreateForm((f) => ({ ...f, path_prefix: e.detail.value }))}
                placeholder="/"
              />
            </FormField>
            <FormField
              label="Container FQDN"
              description='Container name, e.g. "ecouniversal" or "backend.myapp" for compose'
              constraintText="Required"
            >
              <Input
                value={createForm.container_fqdn}
                onChange={(e) => setCreateForm((f) => ({ ...f, container_fqdn: e.detail.value }))}
                placeholder="ecouniversal"
              />
            </FormField>
            <FormField
              label="Container port"
              description="Port the container listens on"
              constraintText="Required"
            >
              <Input
                type="number"
                value={createForm.container_port}
                onChange={(e) => setCreateForm((f) => ({ ...f, container_port: e.detail.value }))}
                placeholder="8080"
              />
            </FormField>
            <FormField label="Response timeout (seconds)" description="How long to wait for a backend response. Leave blank for 30 seconds.">
              <Input
                type="number"
                value={createForm.response_timeout_seconds}
                onChange={(e) => setCreateForm((f) => ({ ...f, response_timeout_seconds: e.detail.value }))}
                placeholder="30"
              />
            </FormField>
          </SpaceBetween>
        </Form>
      </Modal>
    </ContentLayout>
  );
}
