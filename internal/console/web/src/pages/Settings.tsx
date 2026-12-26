import { useEffect, useState, type ReactNode } from "react";
import { api, errorText } from "../api";
import { useLang } from "../i18n";
import { CopyButton, ErrorLine, Loading, Note, PageHeader } from "../ui";

/** Read-only view of GET /api/config (secrets masked server-side). */
export function Settings() {
  const { t } = useLang();
  const [config, setConfig] = useState<unknown>(undefined);
  const [error, setError] = useState<unknown>(null);

  useEffect(() => {
    api
      .config()
      .then(setConfig)
      .catch((e) => setError(e));
  }, []);

  const text = config === undefined ? "" : JSON.stringify(config, null, 2);

  return (
    <div>
      <PageHeader title={t("settingsTitle")} desc={t("settingsDesc")} actions={text && <CopyButton text={text} />} />
      <Note>{t("secretsMasked")}</Note>
      <ErrorLine error={error ? errorText(error, t) : null} />
      {config === undefined ? (
        error ? null : (
          <div className="sheet">
            <Loading />
          </div>
        )
      ) : (
        <div className="sheet w-fit max-w-full min-w-[min(100%,40rem)] px-5 py-4">
          <pre className="json-view">
            <JsonValue value={config} indent={0} />
          </pre>
        </div>
      )}
    </div>
  );
}

const MASK = "••••••";

/** Tiny recursive JSON renderer with syntax colours; masked secrets stand out. */
function JsonValue({ value, indent }: { value: unknown; indent: number }): ReactNode {
  const pad = "  ".repeat(indent + 1);
  const close = "  ".repeat(indent);
  if (value === null) return <span className="json-null">null</span>;
  if (typeof value === "string") {
    if (value.includes(MASK)) {
      const parts = JSON.stringify(value).split(MASK);
      return (
        <span className="json-str">
          {parts.map((p, i) => (
            <span key={i}>
              {i > 0 && <span className="json-masked">{MASK}</span>}
              {p}
            </span>
          ))}
        </span>
      );
    }
    return <span className="json-str">{JSON.stringify(value)}</span>;
  }
  if (typeof value === "number") return <span className="json-num">{String(value)}</span>;
  if (typeof value === "boolean") return <span className="json-bool">{String(value)}</span>;
  if (Array.isArray(value)) {
    if (value.length === 0) return "[]";
    return (
      <>
        {"[\n"}
        {value.map((v, i) => (
          <span key={i}>
            {pad}
            <JsonValue value={v} indent={indent + 1} />
            {i < value.length - 1 ? ",\n" : "\n"}
          </span>
        ))}
        {close}
        {"]"}
      </>
    );
  }
  if (typeof value === "object") {
    const entries = Object.entries(value as Record<string, unknown>);
    if (entries.length === 0) return "{}";
    return (
      <>
        {"{\n"}
        {entries.map(([k, v], i) => (
          <span key={k}>
            {pad}
            <span className="json-key">{JSON.stringify(k)}</span>
            {": "}
            <JsonValue value={v} indent={indent + 1} />
            {i < entries.length - 1 ? ",\n" : "\n"}
          </span>
        ))}
        {close}
        {"}"}
      </>
    );
  }
  return String(value);
}
