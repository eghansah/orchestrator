import { useEffect, useState } from "react";
import Alert from "@cloudscape-design/components/alert";
import Autosuggest from "@cloudscape-design/components/autosuggest";
import ColumnLayout from "@cloudscape-design/components/column-layout";
import Container from "@cloudscape-design/components/container";
import Header from "@cloudscape-design/components/header";
import Box from "@cloudscape-design/components/box";
import Button from "@cloudscape-design/components/button";
import FormField from "@cloudscape-design/components/form-field";
import Input from "@cloudscape-design/components/input";
import Select from "@cloudscape-design/components/select";
import SpaceBetween from "@cloudscape-design/components/space-between";
import Textarea from "@cloudscape-design/components/textarea";
import { api, SecretDeclarations, SecretMount, SecretScope, StoredSecret } from "../api";
import "../pages/secrets.css";

export interface SecretRow {
  service: string;
  name: string; // for a global secret, its name on the Secrets page
  alias: string; // global only: file name the service sees; blank means name
  scope: SecretScope;
  target: string; // container path; blank means /run/secrets/<name>
  value: string; // typed here, sent once, never read back
  env?: string; // variable also set to the value; blank means none
}

export interface SecretForm {
  rows: SecretRow[];
  owners: Record<string, string>; // service ("" for a container) → uid[:gid]
}

export const emptySecretForm = (): SecretForm => ({ rows: [], owners: {} });

// fileName is the name of the file a row's service sees.
export const fileName = (r: SecretRow) => (r.scope === "global" && r.alias.trim()) || r.name.trim();

// composeServices lists the names under the top-level "services:" key. It only
// feeds suggestions, so a layout it cannot read just suggests nothing.
function composeServices(yaml: string): string[] {
  const out: string[] = [];
  let inside = false;
  let indent = 0;
  for (const line of yaml.split("\n")) {
    if (!line.trim() || line.trim().startsWith("#")) continue;
    const depth = line.length - line.trimStart().length;
    if (depth === 0) {
      inside = /^services:\s*(#.*)?$/.test(line);
    } else if (inside) {
      indent ||= depth;
      const key = depth === indent && line.trim().match(/^["']?([\w.-]+)["']?\s*:/);
      if (key) out.push(key[1]);
    }
  }
  return out;
}

// legacyMountRows turns old-style stack secret mounts into rows of this form.
export function legacyMountRows(mounts?: SecretMount[]): SecretRow[] {
  return (mounts ?? []).map((m) => {
    // A mount elsewhere in /run/secrets is just another file name.
    const renamed = m.target?.match(/^\/run\/secrets\/([^/]+)$/)?.[1];
    return {
      service: m.service,
      name: m.secret_name,
      alias: renamed && renamed !== m.secret_name ? renamed : "",
      scope: "global" as SecretScope,
      target: m.target && !renamed ? m.target : "",
      value: "",
    };
  });
}

export function toSecretForm(d: SecretDeclarations): SecretForm {
  return {
    rows: (d.secrets ?? []).map((s) => ({
      service: s.service ?? "",
      name: s.global || s.name,
      alias: s.global ? s.name : "",
      scope: s.scope ?? "workload",
      target: s.target ?? "",
      value: "",
      env: s.env,
    })),
    owners: { ...(d.secret_owners ?? {}) },
  };
}

// Rows without a name are ignored, like other empty rows in these forms.
export function toDeclarations(form: SecretForm, isStack: boolean): SecretDeclarations {
  const rows = form.rows.filter((r) => r.name.trim());
  const secrets = rows.map((r) => ({
    service: isStack ? r.service.trim() : "",
    name: fileName(r),
    global: fileName(r) !== r.name.trim() ? r.name.trim() : undefined,
    scope: r.scope,
    target: r.target.trim() || undefined,
    env: r.env?.trim() || undefined,
  }));
  const owners: Record<string, string> = {};
  for (const [service, owner] of Object.entries(form.owners)) {
    if (owner.trim() && secrets.some((s) => s.service === service)) owners[service] = owner.trim();
  }
  return {
    secrets: secrets.length ? secrets : undefined,
    secret_owners: Object.keys(owners).length ? owners : undefined,
  };
}

// missingValue names the first workload secret that has neither a typed value
// nor a stored one. A workload submitted without it could not start.
export async function missingValue(workload: string, form: SecretForm, isStack: boolean): Promise<string | null> {
  const own = form.rows.filter((r) => r.name.trim() && r.scope === "workload" && !r.value);
  if (!own.length) return null;
  const stored = await api.listWorkloadSecrets(workload);
  const found = own.find((r) => !stored.some((s) => (s.service ?? "") === (isStack ? r.service.trim() : "") && s.name === r.name.trim()));
  return found ? found.name : null;
}

export async function saveSecretValues(workload: string, form: SecretForm, isStack: boolean): Promise<void> {
  for (const r of form.rows) {
    if (r.scope !== "workload" || !r.name.trim() || !r.value) continue;
    await api.setWorkloadSecret({ workload, service: isStack ? r.service.trim() : "", name: r.name.trim(), value: r.value });
  }
}

const SCOPES = [
  { value: "workload", label: "This workload's own" },
  { value: "global", label: "Global secret" },
];

const label = (s: StoredSecret) => (s.service ? `${s.service}: ${s.name}` : s.name);

interface Props {
  workload: string; // name the values are stored under
  isStack: boolean;
  form: SecretForm;
  onChange: (form: SecretForm) => void;
  composeYaml?: string; // suggests service names
}

export default function WorkloadSecrets({ workload, isStack, form, onChange, composeYaml = "" }: Props) {
  const [stored, setStored] = useState<StoredSecret[]>([]);
  const [globals, setGlobals] = useState<string[]>([]);
  const [notReady, setNotReady] = useState<string | null>(null);
  const [doomed, setDoomed] = useState<StoredSecret | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [shown, setShown] = useState(false);

  const used = form.rows.length > 0;

  useEffect(() => {
    api.listSecrets().then((s) => setGlobals(s.map((x) => x.name).sort())).catch(() => {});
  }, []);

  useEffect(() => {
    if (!used) return;
    api.getOpenBaoStatus()
      .then((s) => setNotReady(s.workloadSecretsReady ? null : s.workloadSecretsError || s.error || "OpenBao is not configured"))
      .catch((e) => setNotReady(String(e)));
  }, [used]);

  function loadStored() {
    if (!workload) { setStored([]); return; }
    api.listWorkloadSecrets(workload).then(setStored).catch(() => setStored([]));
  }

  // Wait for typing in the name field to stop.
  useEffect(() => {
    setDoomed(null);
    setError(null);
    const t = setTimeout(loadStored, 300);
    return () => clearTimeout(t);
  }, [workload]);

  const serviceOf = (r: SecretRow) => (isStack ? r.service.trim() : "");
  const isStored = (r: SecretRow) => stored.some((s) => (s.service ?? "") === serviceOf(r) && s.name === r.name.trim());
  const undeclared = stored.filter(
    (s) => !form.rows.some((r) => r.scope === "workload" && serviceOf(r) === (s.service ?? "") && r.name.trim() === s.name),
  );
  const composeNames = isStack ? composeServices(composeYaml) : [];
  const services = [...new Set(form.rows.filter((r) => r.name.trim()).map(serviceOf))].filter((s) => !isStack || s);

  function setRow(i: number, change: Partial<SecretRow>) {
    onChange({ ...form, rows: form.rows.map((r, j) => (j === i ? { ...r, ...change } : r)) });
  }

  async function deleteValue(s: StoredSecret) {
    setError(null);
    try {
      await api.deleteWorkloadSecret({ workload, service: s.service ?? "", name: s.name });
      loadStored();
    } catch (e) {
      setError(String(e));
    } finally {
      setDoomed(null);
    }
  }

  return (
    <FormField
      label="Secrets"
      description="Each one appears as a read-only file, at /run/secrets/<name> unless you give a mount path. Values go to OpenBao and cannot be read back."
      stretch
    >
      <SpaceBetween size="s">
        {used && notReady && <Alert type="warning" header="Secrets cannot be delivered yet">{notReady}</Alert>}
        {form.rows.map((row, i) => (
          <Container
            key={i}
            header={
              <Header
                variant="h3"
                actions={
                  <Button iconName="remove" onClick={() => onChange({ ...form, rows: form.rows.filter((_, j) => j !== i) })}>
                    Remove
                  </Button>
                }
              >
                {fileName(row) || "New secret"}
              </Header>
            }
          >
            <SpaceBetween size="m">
              <ColumnLayout columns={isStack ? 3 : 2}>
                {isStack && (
                  <FormField label="Service" description="From the Compose file">
                    <Autosuggest
                      value={row.service}
                      onChange={(e) => setRow(i, { service: e.detail.value })}
                      options={composeNames.map((n) => ({ value: n }))}
                      enteredTextLabel={(v) => `Use "${v}"`}
                      empty="No services found in the Compose file"
                      placeholder="Choose a service"
                    />
                  </FormField>
                )}
                <FormField label="Source" description="Where the value comes from">
                  <Select
                    options={SCOPES}
                    selectedOption={SCOPES.find((o) => o.value === row.scope) ?? SCOPES[0]}
                    onChange={(e) => setRow(i, { scope: e.detail.selectedOption.value as SecretScope, name: "", alias: "", value: "" })}
                  />
                </FormField>
                {row.scope === "global" ? (
                  <FormField label="Global secret" description="From the Secrets page">
                    <Select
                      options={globals.map((n) => ({ value: n, label: n }))}
                      selectedOption={row.name ? { value: row.name, label: row.name } : null}
                      onChange={(e) => setRow(i, { name: e.detail.selectedOption.value ?? "" })}
                      placeholder="Choose a secret"
                      empty="No global secrets yet"
                    />
                  </FormField>
                ) : (
                  <FormField label="Name" description="Also the file name">
                    <Input value={row.name} onChange={(e) => setRow(i, { name: e.detail.value })} placeholder="DB_PASSWORD" />
                  </FormField>
                )}
              </ColumnLayout>
              <ColumnLayout columns={row.scope === "global" ? 2 : 1}>
                {row.scope === "global" && (
                  <FormField label={<>File name <i>- optional</i></>} description="The name your service expects, if different">
                    <Input value={row.alias} onChange={(e) => setRow(i, { alias: e.detail.value })} placeholder={row.name || "Same as the global secret"} />
                  </FormField>
                )}
                <FormField label={<>Mount path <i>- optional</i></>} description="To put the file outside /run/secrets">
                  <Input value={row.target} onChange={(e) => setRow(i, { target: e.detail.value })} placeholder={`/run/secrets/${fileName(row) || "NAME"}`} />
                </FormField>
              </ColumnLayout>
              <FormField
                label={<>Environment variable <i>- optional</i></>}
                description="Also set this variable to the value, for a service that cannot read a file. Child processes and crash reports can expose it."
                constraintText="Cannot be combined with a mount path."
              >
                <Input value={row.env ?? ""} onChange={(e) => setRow(i, { env: e.detail.value })} placeholder="POSTGRES_PWD" />
              </FormField>
              {row.scope === "workload" && (
                <FormField label="Value" stretch>
                  <div className={shown ? undefined : "secret-value-masked"}>
                    <Textarea
                      rows={2}
                      spellcheck={false}
                      value={row.value}
                      onChange={(e) => setRow(i, { value: e.detail.value })}
                      placeholder={isStored(row) ? "A value is stored. Leave blank to keep it." : "Value"}
                    />
                  </div>
                  {isStored(row) && (
                    <Button variant="inline-link" onClick={() => setDoomed({ service: serviceOf(row), name: row.name.trim() })}>
                      Delete stored value
                    </Button>
                  )}
                </FormField>
              )}
            </SpaceBetween>
          </Container>
        ))}
        <SpaceBetween direction="horizontal" size="xs">
          <Button
            iconName="add-plus"
            onClick={() => {
              const service = composeNames.length === 1 ? composeNames[0] : "";
              onChange({ ...form, rows: [...form.rows, { service, name: "", alias: "", scope: "workload", target: "", value: "" }] });
            }}
          >
            Add secret
          </Button>
          {used && <Button variant="inline-link" onClick={() => setShown((v) => !v)}>{shown ? "Hide values" : "Show values"}</Button>}
        </SpaceBetween>

        {services.map((service) => (
          <FormField
            key={service}
            label={<>{service ? `File owner for ${service}` : "File owner"} <i>- optional</i></>}
            constraintText="Leave blank to let any user in the container read the files. Give a numeric uid or uid:gid to restrict them to that user."
          >
            <Input value={form.owners[service] ?? ""} onChange={(e) => onChange({ ...form, owners: { ...form.owners, [service]: e.detail.value } })} placeholder="1000" />
          </FormField>
        ))}

        {undeclared.length > 0 && (
          <Alert type="info" header="Stored but not listed above">
            These are still delivered whenever the service has secrets. Delete a value to stop that.
            {undeclared.map((s) => (
              <Box key={label(s)}>
                <code>{label(s)}</code> <Button variant="inline-link" onClick={() => setDoomed(s)}>Delete stored value</Button>
              </Box>
            ))}
          </Alert>
        )}
        {doomed && (
          <Alert
            type="warning"
            header={`Permanently delete the value of ${label(doomed)}?`}
            action={
              <SpaceBetween direction="horizontal" size="xs">
                <Button onClick={() => setDoomed(null)}>Cancel</Button>
                <Button onClick={() => deleteValue(doomed)}>Delete value</Button>
              </SpaceBetween>
            }
          >
            This takes effect now, even if you close this form without saving. It cannot be restored.
          </Alert>
        )}
        {error && <Alert type="error">{error}</Alert>}
      </SpaceBetween>
    </FormField>
  );
}
