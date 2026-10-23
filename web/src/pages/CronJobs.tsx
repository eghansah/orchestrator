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
  StatusIndicator,
} from "@cloudscape-design/components";
import Table from "../components/SortedTable";

import { api, CronJob } from "../api";
import { formatAge } from "../api";

interface Props {
  onNavigate: (page: string) => void;
}

const deliveryOptions: SelectProps.Option[] = [
  { value: "at_least_once", label: "At-least-once", description: "retries on ambiguous failure" },
  { value: "at_most_once", label: "At-most-once", description: "never retries; a missed run is accepted" },
];

export default function CronJobs({ onNavigate }: Props) {
  const [jobs, setJobs] = useState<CronJob[]>([]);
  const [loading, setLoading] = useState(true);
  const [flash, setFlash] = useState<FlashbarProps.MessageDefinition[]>([]);
  const [creating, setCreating] = useState(false);
  const [createForm, setCreateForm] = useState({
    name: "",
    schedule: "",
    image: "",
    command: "",
    timeout: "5m",
    delivery_tag: "at_least_once",
  });
  const [selected, setSelected] = useState<CronJob[]>([]);

  const load = useCallback(async () => {
    try {
      const data = await api.listCronJobs();
      setJobs(data ?? []);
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
    if (!createForm.name) {
      addFlash("error", "A name is required");
      return;
    }
    if (!createForm.schedule) {
      addFlash("error", "A cron schedule is required");
      return;
    }
    if (!createForm.image) {
      addFlash("error", "An image is required");
      return;
    }
    const timeoutSeconds = parseDurationSeconds(createForm.timeout);
    if (!timeoutSeconds) {
      addFlash("error", 'A valid timeout is required, e.g. "30s" or "5m"');
      return;
    }
    try {
      const resp = await api.createCronJob({
        name: createForm.name,
        schedule: createForm.schedule,
        image: createForm.image,
        command: createForm.command.trim() ? createForm.command.trim().split(/\s+/) : undefined,
        timeout_seconds: timeoutSeconds,
        delivery_tag: createForm.delivery_tag as "at_least_once" | "at_most_once",
      });
      if (!resp.accepted) {
        addFlash("error", resp.reason || "rejected");
      } else {
        addFlash("success", `Cron job ${createForm.name} created (${resp.job_id})`);
        setCreating(false);
        setCreateForm({ name: "", schedule: "", image: "", command: "", timeout: "5m", delivery_tag: "at_least_once" });
        load();
      }
    } catch (e) {
      addFlash("error", String(e));
    }
  }

  async function handleTogglePaused(job: CronJob) {
    try {
      await api.setCronJobPaused(job.id, !job.paused);
      addFlash("success", job.paused ? `Resumed ${job.name}` : `Paused ${job.name}`);
      load();
    } catch (e) {
      addFlash("error", String(e));
    }
  }

  async function handleRunNow(job: CronJob) {
    try {
      const resp = await api.runCronJobNow(job.id);
      if (!resp.accepted) {
        addFlash("error", resp.reason || "rejected");
      } else {
        addFlash("success", `Firing ${resp.firing_id} started for ${job.name}`);
      }
    } catch (e) {
      addFlash("error", String(e));
    }
  }

  async function handleDelete() {
    for (const job of selected) {
      try {
        await api.deleteCronJob(job.id);
        addFlash("success", `Deleted ${job.name}`);
      } catch (e) {
        addFlash("error", String(e));
      }
    }
    setSelected([]);
    load();
  }

  const selectedDeliveryOption =
    deliveryOptions.find((o) => o.value === createForm.delivery_tag) ?? deliveryOptions[0];

  return (
    <ContentLayout
      notifications={<Flashbar items={flash} />}
      header={
        <Header
          variant="h1"
          description="Scheduled, image-based jobs that run on whichever cluster node has room. Firings are claimed via Raft, so a job never runs twice for the same scheduled time."
          actions={<Button iconName="refresh" onClick={load}>Refresh</Button>}
        >
          Cron Jobs
        </Header>
      }
    >
      <Table
        loading={loading}
        loadingText="Loading cron jobs"
        header={
          <Header
            actions={
              <SpaceBetween direction="horizontal" size="xs">
                <Button disabled={selected.length === 0} onClick={handleDelete}>
                  Delete
                </Button>
                <Button variant="primary" onClick={() => setCreating(true)}>
                  Create cron job
                </Button>
              </SpaceBetween>
            }
          >
            Cron Jobs
          </Header>
        }
        selectionType="multi"
        selectedItems={selected}
        onSelectionChange={(e) => setSelected(e.detail.selectedItems)}
        trackBy="id"
        columnDefinitions={[
          {
            id: "name",
            header: "Name",
            cell: (j) => (
              <Button variant="inline-link" onClick={() => onNavigate("cron-job-" + j.id)}>
                {j.name}
              </Button>
            ),
          },
          { id: "schedule", header: "Schedule", cell: (j) => j.schedule },
          { id: "image", header: "Image", cell: (j) => j.image },
          { id: "delivery", header: "Delivery", cell: (j) => j.delivery_tag === "at_most_once" ? "at-most-once" : "at-least-once" },
          {
            id: "status",
            header: "Status",
            cell: (j) => (
              <StatusIndicator type={j.paused ? "stopped" : "success"}>
                {j.paused ? "Paused" : "Active"}
              </StatusIndicator>
            ),
          },
          { id: "next_run", header: "Next run", cell: (j) => (j.paused || !j.next_run_at ? "—" : `in ${formatUntil(j.next_run_at)}`) },
          { id: "age", header: "Age", cell: (j) => formatAge(j.created_at) },
          {
            id: "actions",
            header: "Actions",
            cell: (j) => (
              <SpaceBetween direction="horizontal" size="xs">
                <Button onClick={() => handleTogglePaused(j)}>{j.paused ? "Resume" : "Pause"}</Button>
                <Button onClick={() => handleRunNow(j)}>Run now</Button>
              </SpaceBetween>
            ),
          },
        ]}
        items={jobs}
        empty="No cron jobs"
      />

      <Modal
        visible={creating}
        onDismiss={() => setCreating(false)}
        header="Create cron job"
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
            <FormField label="Name" constraintText="Required, unique cluster-wide">
              <Input
                value={createForm.name}
                onChange={(e) => setCreateForm((f) => ({ ...f, name: e.detail.value }))}
                placeholder="nightly-backup"
              />
            </FormField>
            <FormField
              label="Schedule"
              description={cronPreview(createForm.schedule)}
              constraintText="Required, standard 5-field cron expression"
            >
              <Input
                value={createForm.schedule}
                onChange={(e) => setCreateForm((f) => ({ ...f, schedule: e.detail.value }))}
                placeholder="0 3 * * *"
              />
            </FormField>
            <FormField label="Image" constraintText="Required">
              <Input
                value={createForm.image}
                onChange={(e) => setCreateForm((f) => ({ ...f, image: e.detail.value }))}
                placeholder="alpine:latest"
              />
            </FormField>
            <FormField label="Command" description="Space-separated; leave blank to use the image's default">
              <Input
                value={createForm.command}
                onChange={(e) => setCreateForm((f) => ({ ...f, command: e.detail.value }))}
                placeholder="./backup.sh"
              />
            </FormField>
            <FormField label="Timeout" description='e.g. "30s" or "5m"' constraintText="Required">
              <Input
                value={createForm.timeout}
                onChange={(e) => setCreateForm((f) => ({ ...f, timeout: e.detail.value }))}
                placeholder="5m"
              />
            </FormField>
            <FormField
              label="Delivery"
              description="What happens when a firing's outcome is ambiguous (e.g. the node went unreachable mid-run)"
            >
              <Select
                options={deliveryOptions}
                selectedOption={selectedDeliveryOption}
                onChange={(e) =>
                  setCreateForm((f) => ({ ...f, delivery_tag: e.detail.selectedOption.value ?? "at_least_once" }))
                }
              />
            </FormField>
          </SpaceBetween>
        </Form>
      </Modal>
    </ContentLayout>
  );
}

// formatUntil is formatAge's mirror for a future timestamp — "time until"
// rather than "time since".
function formatUntil(unixSec: number): string {
  const secs = Math.max(0, unixSec - Math.floor(Date.now() / 1000));
  if (secs < 60) return `${secs}s`;
  if (secs < 3600) return `${Math.floor(secs / 60)}m${secs % 60}s`;
  if (secs < 86400) return `${Math.floor(secs / 3600)}h${Math.floor((secs % 3600) / 60)}m`;
  return `${Math.floor(secs / 86400)}d${Math.floor((secs % 86400) / 3600)}h`;
}

// parseDurationSeconds accepts simple Go-style durations like "30s", "5m",
// "1h" — enough for the common cron-timeout cases without pulling in a full
// duration-parsing library on the frontend.
function parseDurationSeconds(s: string): number | null {
  const m = /^(\d+)(s|m|h)$/.exec(s.trim());
  if (!m) return null;
  const n = parseInt(m[1], 10);
  switch (m[2]) {
    case "s": return n;
    case "m": return n * 60;
    case "h": return n * 3600;
    default: return null;
  }
}

// cronPreview gives an approximate plain-language description for the
// handful of common schedule shapes, so a typo doesn't silently create a
// job that fires far more or less often than intended. Not a full cron
// parser — unrecognized shapes just show no preview.
function cronPreview(schedule: string): string {
  const s = schedule.trim();
  if (!s) return "";
  if (s === "* * * * *") return "Runs every minute";
  let m = /^\*\/(\d+) \* \* \* \*$/.exec(s);
  if (m) return `Runs every ${m[1]} minutes`;
  m = /^(\d+) \* \* \* \*$/.exec(s);
  if (m) return `Runs every hour at minute ${m[1]}`;
  m = /^(\d+) (\d+) \* \* \*$/.exec(s);
  if (m) return `Runs daily at ${m[2].padStart(2, "0")}:${m[1].padStart(2, "0")}`;
  return "";
}
