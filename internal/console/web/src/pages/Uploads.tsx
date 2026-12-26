import { useCallback, useEffect, useState } from "react";
import { api, errorText, type BucketInfo, type Role, type Upload } from "../api";
import { formatBytes, formatCount } from "../format";
import { useLang } from "../i18n";
import { useNav } from "../nav";
import { can } from "../permissions";
import { buildPath } from "../route";
import { Bytes, Confirm, EmptyState, ErrorLine, Loading, Note, PageHeader, RefreshButton, When } from "../ui";

/** Multipart uploads in progress (GET /api/uploads), abortable by admins. */
export function Uploads({ role }: { role: Role }) {
  const { t, lang } = useLang();
  const { route, navigate } = useNav();
  const bucket = route.params.bucket ?? "";
  const [buckets, setBuckets] = useState<BucketInfo[]>([]);
  const [uploads, setUploads] = useState<Upload[] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const canAbort = can(role, "upload.abort");

  useEffect(() => {
    api.listBuckets().then(setBuckets).catch(() => {});
  }, []);

  const load = useCallback(() => {
    setBusy(true);
    api
      .listUploads(bucket || undefined)
      .then((u) => {
        setUploads(u);
        setError(null);
      })
      .catch((e) => setError(e))
      .finally(() => setBusy(false));
  }, [bucket]);
  useEffect(load, [load]);

  const total = uploads?.reduce((a, u) => a + u.bytes, 0) ?? 0;

  return (
    <div>
      <PageHeader
        title={t("uploadsTitle")}
        desc={t("uploadsDesc")}
        actions={
          <>
            <select
              className="field w-auto!"
              value={bucket}
              aria-label={t("bucket")}
              onChange={(e) => navigate(buildPath("uploads", { bucket: e.target.value }))}
            >
              <option value="">{t("allBuckets")}</option>
              {buckets.map((b) => (
                <option key={b.name} value={b.name}>
                  {b.name}
                </option>
              ))}
            </select>
            <RefreshButton onClick={load} busy={busy} />
          </>
        }
      />

      <Note>{t("uploadsTtlNote")}</Note>
      <ErrorLine error={error ? errorText(error, t) : null} />

      {uploads === null ? (
        error ? null : <Loading />
      ) : uploads.length === 0 ? (
        <EmptyState>{t("noUploads")}</EmptyState>
      ) : (
        <div className="sheet overflow-x-auto">
          <table className="data-table data-table-dense md:min-w-[860px]">
            <thead>
              <tr>
                <th scope="col">{t("bucket")}</th>
                <th scope="col">{t("key")}</th>
                <th scope="col" className="hidden md:table-cell">
                  {t("backend")}
                </th>
                <th scope="col" className="hidden md:table-cell">
                  {t("started")}
                </th>
                <th scope="col" className="hidden text-right md:table-cell">
                  {t("parts")}
                </th>
                <th scope="col" className="text-right">
                  {t("uploadedBytes")}
                </th>
                <th scope="col" className="hidden text-right md:table-cell">
                  {t("sizeHint")}
                </th>
                {canAbort && (
                  <th scope="col" className="cell-actions text-right">
                    <span className="sr-only">{t("ops")}</span>
                  </th>
                )}
              </tr>
            </thead>
            <tbody>
              {uploads.map((u) => (
                <tr key={u.upload_id}>
                  <td className="font-mono text-sm font-medium text-ink">{u.bucket}</td>
                  <td className="max-w-[22rem]">
                    <span className="block truncate font-mono text-sm" title={`${u.key}\nupload_id: ${u.upload_id}`}>
                      {u.key}
                    </span>
                  </td>
                  <td className="hidden font-mono text-xs text-muted md:table-cell">{u.backend}</td>
                  <td className="hidden whitespace-nowrap text-muted md:table-cell">
                    <When ms={u.created_at} />
                  </td>
                  <td className="hidden text-right text-ink-2 tabular-nums md:table-cell">{formatCount(u.parts, lang)}</td>
                  <td className="text-right text-ink-2">
                    <Bytes n={u.bytes} />
                  </td>
                  <td className="hidden text-right text-ink-2 md:table-cell">
                    {u.hint_bytes > 0 ? <Bytes n={u.hint_bytes} /> : <span className="text-quiet">-</span>}
                  </td>
                  {canAbort && (
                    <td className="cell-actions text-right">
                      <Confirm
                        small
                        danger
                        action={t("abort")}
                        target={`${u.bucket}/${u.key}`}
                        message={t("abortUploadWarn")}
                        onConfirm={async () => {
                          try {
                            await api.abortUpload(u.upload_id);
                          } catch (e) {
                            setError(e);
                          }
                          load();
                        }}
                      />
                    </td>
                  )}
                </tr>
              ))}
            </tbody>
          </table>
          <div className="sheet-foot">
            {t("uploadsSummary", { n: formatCount(uploads.length, lang), bytes: formatBytes(total) })}
          </div>
        </div>
      )}
    </div>
  );
}
