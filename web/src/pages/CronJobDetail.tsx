import { useCallback, useEffect, useState } from "react";
import {
  Alert,
  Box,
  Button,
  ColumnLayout,
  Container,
  ContentLayout,
  Flashbar,
  FlashbarProps,
  Header,
  Modal,
  SpaceBetween,
  Spinner,
  StatusIndicator,
  StatusIndicatorProps,
} from "@cloudscape-design/components";
import Table from "../components/SortedTable";
import { api, CronFiring, CronJob, formatAge } from "../api";

interface Props {
  jobId: string;
  onNavigate: (page: string) => void;
}

function firingStatus(status: string): StatusIndicatorProps.Type {
  switch (status) {
    case "succeeded": return "success";
    case "failed":     return "error";
    case "lost":       return "warning";
    case "running":    return "in-progress";
    case "claimed":    return "pending";
    default:           return "info";
  }
}

export default function CronJobDetail({ jobId, onNavigate }: Props) {
  const [job, setJob] = useState<CronJob | null>(null);
  const [firings, setFirings] = useState<CronFiring[]>([]);
  const [loading, setLoading] = useState(true);
  const [flash, setFlash] = useState<FlashbarProps.MessageDefinition[]>([]);
  const [deleteConfirm, setDeleteConfirm] = useState(false);
  const [outputFiring, setOutputFiring] = useState<CronFiring | null>(null);

  function addFlash(type: FlashbarProps.Type, msg: string) {
    const id = String(Date.now());
    setFlash((f) => [
      ...f,
      { type, content: msg, id, dismissible: true, onDismiss: () => setFlash((f) => f.filter((x) => x.id !== id)) },
    ]);
  }

  const load = useCallback(async () => {
    try {
      const [jobs, firingsData] = await Promise.all([api.listCronJobs(), api.listCronFirings(jobId)]);
      setJob((jobs ?? []).find((j) => j.id === jobId) ?? null);
      setFirings(firingsData ?? []);
    } catch (e) {
      addFlash("error", String(e));
    } finally {
      setLoading(false);
    }
  }, [jobId]);

  useEffect(() => {
    load();
    const id = setInterval(load, 5000);
    return () => clearInterval(id);
  }, [load]);

  async function handleTogglePaused() {
    if (!job) return;
    try {
      await api.setCronJobPaused(job.id, !job.paused);
      load();
    } catch (e) {
      addFlash("error", String(e));
    }
  }

  async function handleRunNow() {
    if (!job) return;
    try {
      const resp = await api.runCronJobNow(job.id);
      if (!resp.accepted) {
        addFlash("error", resp.reason || "rejected");
      } else {
        addFlash("success", `Firing ${resp.firing_id} started`);
        load();
      }
    } catch (e) {
      addFlash("error", String(e));
    }
  }

  async function handleDelete() {
    if (!job) return;
    try {
      await api.deleteCronJob(job.id);
      onNavigate("cron-jobs");
    } catch (e) {
      addFlash("error", String(e));
      setDeleteConfirm(false);
    }
  }

  if (loading) return <Spinner />;
  if (!job) {
    return (
      <ContentLayout header={<Header variant="h1">Cron job not found</Header>}>
        <Button variant="inline-link" onClick={() => onNavigate("cron-jobs")}>
          ← Back to Cron Jobs
        </Button>
      </ContentLayout>
    );
  }

  const running = firings.find((f) => f.status === "running" || f.status === "claimed");

  return (
    <ContentLayout
      notifications={<Flashbar items={flash} />}
      header={
        <Header
          variant="h1"
          actions={
            <SpaceBetween direction="horizontal" size="xs">
              <Button onClick={handleTogglePaused}>{job.paused ? "Resume" : "Pause"}</Button>
              <Button onClick={handleRunNow}>Run now</Button>
              <Button variant="normal" onClick={() => setDeleteConfirm(true)}>
                Delete
              </Button>
            </SpaceBetween>
          }
        >
          {job.name}
        </Header>
      }
    >
      <SpaceBetween size="l">
        <Button variant="inline-link" onClick={() => onNavigate("cron-jobs")}>
          ← Back to Cron Jobs
        </Button>

        <Container header={<Header variant="h2">Job details</Header>}>
          <ColumnLayout columns={3} variant="text-grid">
            <div>
              <Box variant="awsui-key-label">Schedule</Box>
              <Box>{job.schedule}</Box>
            </div>
            <div>
              <Box variant="awsui-key-label">Image</Box>
              <Box>{job.image}</Box>
            </div>
            <div>
              <Box variant="awsui-key-label">Status</Box>
              <StatusIndicator type={job.paused ? "stopped" : "success"}>
                {job.paused ? "Paused" : "Active"}
              </StatusIndicator>
            </div>
            <div>
              <Box variant="awsui-key-label">Delivery</Box>
              <Box>{job.delivery_tag === "at_most_once" ? "at-most-once" : "at-least-once"}</Box>
            </div>
            <div>
              <Box variant="awsui-key-label">Timeout</Box>
              <Box>{job.timeout_seconds}s</Box>
            </div>
            <div>
              <Box variant="awsui-key-label">Age</Box>
              <Box>{formatAge(job.created_at)}</Box>
            </div>
            {running && (
              <div>
                <Box variant="awsui-key-label">Current firing</Box>
                <StatusIndicator type={firingStatus(running.status)}>
                  {running.status} on {running.node_id || "—"}
                </StatusIndicator>
              </div>
            )}
          </ColumnLayout>
        </Container>

        <Container header={<Header variant="h2">Firing history</Header>}>
          <Table
            columnDefinitions={[
              { id: "scheduled_at", header: "Scheduled at", cell: (f) => new Date(f.scheduled_at * 1000).toLocaleString() },
              { id: "node", header: "Node", cell: (f) => f.node_id || "—" },
              {
                id: "status",
                header: "Status",
                cell: (f) => <StatusIndicator type={firingStatus(f.status)}>{f.status}</StatusIndicator>,
              },
              { id: "attempt", header: "Attempt", cell: (f) => f.attempt },
              { id: "exit_code", header: "Exit code", cell: (f) => (f.finished_at ? f.exit_code : "—") },
              { id: "duration", header: "Duration", cell: (f) => (f.duration_ms ? `${(f.duration_ms / 1000).toFixed(1)}s` : "—") },
              { id: "age", header: "Age", cell: (f) => formatAge(f.claimed_at) },
              {
                id: "output",
                header: "Output",
                cell: (f) =>
                  f.status === "failed" || f.status === "lost" ? (
                    <Button variant="inline-link" onClick={() => setOutputFiring(f)}>
                      View output
                    </Button>
                  ) : (
                    "—"
                  ),
              },
            ]}
            items={firings}
            compare={(a, b) => b.scheduled_at - a.scheduled_at || b.attempt - a.attempt}
            empty="No firings yet"
          />
        </Container>
      </SpaceBetween>

      {/* ── Output modal ───────────────────────────────────────────────── */}
      <Modal
        visible={!!outputFiring}
        onDismiss={() => setOutputFiring(null)}
        size="large"
        header={outputFiring ? `Output — ${new Date(outputFiring.scheduled_at * 1000).toLocaleString()}` : "Output"}
        footer={
          <Box float="right">
            <Button variant="primary" onClick={() => setOutputFiring(null)}>
              Close
            </Button>
          </Box>
        }
      >
        {outputFiring?.error && <Alert type="error">{outputFiring.error}</Alert>}
        <pre
          style={{
            margin: 0,
            padding: "8px",
            fontFamily: "monospace",
            fontSize: "0.8rem",
            whiteSpace: "pre-wrap",
            wordBreak: "break-all",
            maxHeight: "60vh",
            overflowY: "auto",
            background: "var(--color-background-code-editor-status-bar)",
          }}
        >
          {outputFiring?.output_tail || "(no output)"}
        </pre>
      </Modal>

      {/* ── Delete confirm modal ───────────────────────────────────────── */}
      <Modal
        visible={deleteConfirm}
        onDismiss={() => setDeleteConfirm(false)}
        header="Delete cron job"
        footer={
          <SpaceBetween direction="horizontal" size="xs">
            <Button variant="link" onClick={() => setDeleteConfirm(false)}>Cancel</Button>
            <Button variant="primary" onClick={handleDelete}>Delete</Button>
          </SpaceBetween>
        }
      >
        Are you sure you want to delete <strong>{job.name}</strong>? This cannot be undone. Its firing history is kept but will no longer be reachable from this page.
      </Modal>
    </ContentLayout>
  );
}
