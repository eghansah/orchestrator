import Table, { TableProps } from "@cloudscape-design/components/table";

const names = new Intl.Collator(undefined, { numeric: true, sensitivity: "base" });

function itemName(item: unknown): string {
  if (typeof item === "string") return item.split("=", 1)[0];
  if (!item || typeof item !== "object") return "";
  const row = item as Record<string, unknown>;
  for (const key of ["name", "username", "label", "container_fqdn", "destination", "key", "id"]) {
    const value = row[key];
    if (typeof value === "string" && value) return value;
  }
  return "";
}

// Keep API data immutable and apply the same alphabetical, natural ordering
// to every console table, including data refreshed in the background.
// compare replaces it only where rows have no meaningful name (history).
export default function SortedTable<T>({
  items = [], getName = itemName, compare, ...props
}: TableProps<T> & { getName?: (item: T) => string; compare?: (a: T, b: T) => number }) {
  const ordered = [...items].sort(compare ?? ((a, b) => names.compare(getName(a), getName(b))));
  return <Table<T> {...props} items={ordered} />;
}
