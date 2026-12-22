import { useState } from "react";
import Alert from "@cloudscape-design/components/alert";
import Box from "@cloudscape-design/components/box";
import Button from "@cloudscape-design/components/button";
import Form from "@cloudscape-design/components/form";
import FormField from "@cloudscape-design/components/form-field";
import Input from "@cloudscape-design/components/input";
import Modal from "@cloudscape-design/components/modal";
import Select from "@cloudscape-design/components/select";
import SpaceBetween from "@cloudscape-design/components/space-between";
import Textarea from "@cloudscape-design/components/textarea";
import WorkloadSecrets, { emptySecretForm, missingValue, saveSecretValues, toDeclarations } from "./WorkloadSecrets";
import { api, type RunRequest } from "../api";

interface Props {
  visible: boolean;
  onDismiss: () => void;
  onSuccess: (workloadId: string) => void;
}

const empty = { name: "", image: "", command: "", env: "", ports: "", restart: "always", cpus: "", memory: "" };

const restartOptions = [
  { value: "always", label: "Always", description: "Restart in place whenever it exits" },
  { value: "on-failure", label: "On failure", description: "Restart on a non-zero exit; a clean exit stops it" },
  { value: "never", label: "Never", description: "Any exit stops the workload" },
];

export default function SubmitContainer({ visible, onDismiss, onSuccess }: Props) {
  // Errors must show inside the open form, not on the page behind it.
  const [error, setError] = useState<string | null>(null);
  const [fields, setFields] = useState(empty);
  const [submitting, setSubmitting] = useState(false);
  const [secrets, setSecrets] = useState(emptySecretForm());

  function set(key: keyof typeof empty) {
    return (value: string) => setFields((f) => ({ ...f, [key]: value }));
  }

  function reset() {
    setError(null);
    setFields(empty);
    setSecrets(emptySecretForm());
  }

  async function handleSubmit() {
    if (!fields.name || !fields.image) {
      setError("Name and Image are required");
      return;
    }
    setSubmitting(true);
    setError(null);
    try {
      // Values must be in place before the workload is placed.
      const missing = await missingValue(fields.name.trim(), secrets, false);
      if (missing) { setError(`Secret "${missing}" needs a value`); return; }
      await saveSecretValues(fields.name.trim(), secrets, false);
      const res = await api.submitContainer({
        name: fields.name.trim(),
        image: fields.image.trim(),
        command: fields.command.trim() ? fields.command.trim().split(/\s+/) : [],
        env: fields.env.split("\n").map((s) => s.trim()).filter(Boolean),
        ports: fields.ports.split("\n").map((s) => s.trim()).filter(Boolean),
        cpus: fields.cpus.trim(),
        memory: fields.memory.trim(),
        restart_policy: fields.restart as RunRequest["restart_policy"],
        ...toDeclarations(secrets, false),
      });
      if (!res.accepted) {
        setError(`Rejected: ${res.reason}`);
      } else {
        reset();
        onSuccess(res.workload_id ?? "");
      }
    } catch (e) {
      setError(String(e));
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Modal
      visible={visible}
      onDismiss={() => { reset(); onDismiss(); }}
      header="Submit Container"
      footer={
        <Box float="right">
          <SpaceBetween direction="horizontal" size="xs">
            <Button variant="link" onClick={() => { reset(); onDismiss(); }}>
              Cancel
            </Button>
            <Button variant="primary" loading={submitting} onClick={handleSubmit}>
              Submit
            </Button>
          </SpaceBetween>
        </Box>
      }
    >
      <Form>
        <SpaceBetween size="m">
          <FormField label="Name" constraintText="Container name (alphanumeric, dashes, dots)">
            <Input value={fields.name} onChange={(e) => set("name")(e.detail.value)} />
          </FormField>
          <FormField label="Image">
            <Input
              value={fields.image}
              placeholder="nginx:latest"
              onChange={(e) => set("image")(e.detail.value)}
            />
          </FormField>
          <FormField label="Command" constraintText="Optional — space-separated arguments">
            <Input
              value={fields.command}
              placeholder="nginx -g 'daemon off;'"
              onChange={(e) => set("command")(e.detail.value)}
            />
          </FormField>
          <FormField label="Environment variables" constraintText="One KEY=VALUE per line">
            <Textarea
              value={fields.env}
              placeholder={"PORT=8080\nDEBUG=true"}
              onChange={(e) => set("env")(e.detail.value)}
            />
          </FormField>
          <FormField
            label="Ports"
            constraintText="One HOST:CONTAINER[/proto] per line"
          >
            <Textarea
              value={fields.ports}
              placeholder={"8080:80\n9000:9000/udp"}
              onChange={(e) => set("ports")(e.detail.value)}
            />
          </FormField>
          <FormField label="CPU limit" constraintText="Optional. CPUs per instance, also reserved on the node">
            <Input value={fields.cpus} placeholder="0.5" onChange={(e) => set("cpus")(e.detail.value)} />
          </FormField>
          <FormField label="Memory limit" constraintText="Optional. Per instance, also reserved on the node">
            <Input value={fields.memory} placeholder="256m" onChange={(e) => set("memory")(e.detail.value)} />
          </FormField>
          <WorkloadSecrets workload={fields.name.trim()} isStack={false} form={secrets} onChange={setSecrets} />
          <FormField label="Restart policy" constraintText="Enforced by the cluster every 30 s">
            <Select
              selectedOption={restartOptions.find((o) => o.value === fields.restart) ?? restartOptions[0]}
              options={restartOptions}
              onChange={(e) => set("restart")(e.detail.selectedOption.value ?? "always")}
            />
          </FormField>
          {error && <Alert type="error">{error}</Alert>}
        </SpaceBetween>
      </Form>
    </Modal>
  );
}
