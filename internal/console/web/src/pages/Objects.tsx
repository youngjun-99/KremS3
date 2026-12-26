import { useCallback, useEffect, useMemo, useRef, useState, type DragEvent } from "react";
import {
  api,
  deleteKeys,
  errorText,
  type BucketInfo,
  type BulkDeleteResult,
  type ObjectDetail,
  type ObjectList,
  type Role,
} from "../api";
import { formatAbsolute, formatBytes, formatCount, formatPercent } from "../format";
import { Icon } from "../icons";
import { useLang } from "../i18n";
import { Link, useNav } from "../nav";
import { breadcrumbs, childName, folderPrefix, hasMore, mergeListing, parentPrefix } from "../paths";
import { can } from "../permissions";
import { buildPath } from "../route";
import { overwrites, totalProgress, uploadKey } from "../upload";
import { isActive, useUploadQueue, type UploadItem } from "../uploadQueue";
import {
  Bytes,
  ConfirmDialog,
  useDialogFocus,
  CopyButton,
  EmptyState,
  ErrorLine,
  Loading,
  Meter,
  Note,
  Overlay,
  PageHeader,
  RefreshButton,
  SuccessLine,
  TierBadge,
  When,
} from "../ui";

export function Objects({ role }: { role: Role }) {
  const { t } = useLang();
  const { route, navigate } = useNav();
  const [buckets, setBuckets] = useState<BucketInfo[] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const bucket = route.params.bucket ?? "";
  const prefix = route.params.prefix ?? "";

  const loadBuckets = useCallback(() => {
    api
      .listBuckets()
      .then(setBuckets)
      .catch((e) => setError(e));
  }, []);
  useEffect(loadBuckets, [loadBuckets]);

  // no bucket in the URL → open the first configured one
  useEffect(() => {
    if (!bucket && buckets && buckets.length > 0) {
      navigate(buildPath("objects", { bucket: buckets[0].name }), { replace: true });
    }
  }, [bucket, buckets, navigate]);

  const go = useCallback(
    (b: string, p: string) => navigate(buildPath("objects", { bucket: b, prefix: p })),
    [navigate],
  );

  return (
    <div>
      <PageHeader title={t("objectsTitle")} desc={t("objectsDesc")} />
      <ErrorLine error={error ? errorText(error, t) : null} />
      {buckets === null ? (
        error ? null : <Loading />
      ) : buckets.length === 0 ? (
        <EmptyState>{t("noBuckets")}</EmptyState>
      ) : bucket ? (
        <Browser key={bucket} bucket={bucket} prefix={prefix} buckets={buckets} role={role} go={go} onMutated={loadBuckets} />
      ) : null}
    </div>
  );
}

function Browser({
  bucket,
  prefix,
  buckets,
  role,
  go,
  onMutated,
}: {
  bucket: string;
  prefix: string;
  buckets: BucketInfo[];
  role: Role;
  go: (bucket: string, prefix: string) => void;
  /** objects were added or removed — bucket totals are stale */
  onMutated: () => void;
}) {
  const { t, lang } = useLang();
  const queue = useUploadQueue();
  const canUpload = can(role, "object.upload");
  const canDelete = can(role, "object.delete");

  const [listing, setListing] = useState<ObjectList | null>(null);
  const [listError, setListError] = useState<unknown>(null);
  const [loading, setLoading] = useState(false);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [detailKey, setDetailKey] = useState<string | null>(null);
  const [confirmBulk, setConfirmBulk] = useState(false);
  const [bulkResult, setBulkResult] = useState<BulkDeleteResult | null>(null);
  const [actionError, setActionError] = useState<unknown>(null);
  const [pending, setPending] = useState<{ files: File[]; conflicts: string[] } | null>(null);
  const [skippedDirs, setSkippedDirs] = useState(0);
  const [dragging, setDragging] = useState(false);
  const dragDepth = useRef(0);
  const fileInput = useRef<HTMLInputElement>(null);
  const reqId = useRef(0);

  const load = useCallback(
    (opts: { marker?: string; soft?: boolean } = {}) => {
      const id = ++reqId.current;
      setLoading(true);
      if (!opts.marker && !opts.soft) setListing(null);
      api
        .listObjects({ bucket, prefix, marker: opts.marker })
        .then((page) => {
          if (id !== reqId.current) return;
          setListError(null);
          setListing((prev) => (opts.marker ? mergeListing(prev, page) : page));
        })
        .catch((e) => {
          if (id === reqId.current) setListError(e);
        })
        .finally(() => {
          if (id === reqId.current) setLoading(false);
        });
    },
    [bucket, prefix],
  );

  useEffect(() => {
    setSelected(new Set());
    setDetailKey(null);
    setBulkResult(null);
    setActionError(null);
    load();
  }, [load]);

  // re-list once this bucket's uploads have drained
  const doneHere = queue.items.filter((i) => i.bucket === bucket && i.status === "done").length;
  const activeHere = queue.items.some((i) => i.bucket === bucket && isActive(i));
  const seenDone = useRef(doneHere);
  useEffect(() => {
    if (activeHere) return;
    if (doneHere > seenDone.current) {
      load({ soft: true });
      onMutated();
    }
    seenDone.current = doneHere;
  }, [activeHere, doneHere, load, onMutated]);

  const objects = listing?.objects ?? [];
  const prefixes = listing?.prefixes ?? [];
  const allSelected = objects.length > 0 && objects.every((o) => selected.has(o.key));
  const someSelected = selected.size > 0 && !allSelected;
  const selectedBytes = useMemo(
    () => objects.reduce((a, o) => (selected.has(o.key) ? a + o.size : a), 0),
    [objects, selected],
  );

  const toggle = (key: string) =>
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });

  const startUploads = (files: File[]) => {
    if (files.length === 0) return;
    const keys = files.map((f) => uploadKey(prefix, f.name));
    const conflicts = overwrites(
      keys,
      objects.map((o) => o.key),
    );
    if (conflicts.length > 0) setPending({ files, conflicts });
    else queue.enqueue(bucket, prefix, files);
  };

  const hasFiles = (e: DragEvent) => Array.from(e.dataTransfer.types).includes("Files");
  const dropHandlers = canUpload
    ? {
        onDragEnter: (e: DragEvent) => {
          if (!hasFiles(e)) return;
          e.preventDefault();
          dragDepth.current++;
          setDragging(true);
        },
        onDragOver: (e: DragEvent) => {
          if (!hasFiles(e)) return;
          e.preventDefault();
          e.dataTransfer.dropEffect = "copy";
        },
        onDragLeave: () => {
          dragDepth.current = Math.max(0, dragDepth.current - 1);
          if (dragDepth.current === 0) setDragging(false);
        },
        onDrop: (e: DragEvent) => {
          e.preventDefault();
          dragDepth.current = 0;
          setDragging(false);
          const files: File[] = [];
          let dirs = 0;
          const items = Array.from(e.dataTransfer.items ?? []);
          if (items.length > 0) {
            for (const item of items) {
              if (item.kind !== "file") continue;
              if (item.webkitGetAsEntry?.()?.isDirectory) {
                dirs++;
                continue;
              }
              const f = item.getAsFile();
              if (f) files.push(f);
            }
          } else {
            files.push(...Array.from(e.dataTransfer.files));
          }
          setSkippedDirs(dirs);
          startUploads(files);
        },
      }
    : {};

  const runBulkDelete = async () => {
    setConfirmBulk(false);
    setActionError(null);
    setBulkResult(null);
    const keys = [...selected];
    try {
      const r = await deleteKeys(bucket, keys);
      setBulkResult(r);
      setSelected(new Set(r.errors.map((e) => e.key)));
      if (detailKey && r.deleted.includes(detailKey)) setDetailKey(null);
    } catch (e) {
      setActionError(e);
    }
    load({ soft: true });
    onMutated();
  };

  const crumbs = breadcrumbs(prefix);
  const crumbLabel = (label: string) => label || t("emptySegment");
  const listedCount = prefixes.length + objects.length;

  return (
    <div className="space-y-3">
      {/* toolbar: bucket, path, actions */}
      <div className="flex flex-wrap items-center gap-x-3 gap-y-2">
        <select
          className="field w-full! font-mono sm:w-auto!"
          value={bucket}
          aria-label={t("bucket")}
          onChange={(e) => go(e.target.value, "")}
        >
          {buckets.map((b) => (
            <option key={b.name} value={b.name}>
              {b.name} ({formatCount(b.object_count, lang)}, {formatBytes(b.bytes)})
            </option>
          ))}
          {!buckets.some((b) => b.name === bucket) && <option value={bucket}>{bucket}</option>}
        </select>

        <nav aria-label={t("navBreadcrumb")} className="flex w-full min-w-0 flex-wrap items-center font-mono text-sm sm:w-auto sm:flex-1">
          <Link
            href={buildPath("objects", { bucket, prefix: "" })}
            className={`inline-flex min-h-8 items-center rounded-sm px-1.5 ${crumbs.length === 0 ? "font-medium text-ink no-underline" : "text-ink-2 underline decoration-rule-strong underline-offset-4 hover:decoration-ink"}`}
            aria-current={crumbs.length === 0 ? "page" : undefined}
            translate="no"
          >
            {bucket}
          </Link>
          {crumbs.map((c, i) => {
            const last = i === crumbs.length - 1;
            return (
              <span key={c.prefix} className="flex min-w-0 items-center">
                <span className="px-0.5 text-quiet" aria-hidden>
                  /
                </span>
                <Link
                  href={buildPath("objects", { bucket, prefix: c.prefix })}
                  className={`inline-flex min-h-8 max-w-56 items-center truncate rounded-sm px-1.5 ${
                    last ? "font-medium text-ink no-underline" : "text-ink-2 underline decoration-rule-strong underline-offset-4 hover:decoration-ink"
                  } ${c.label ? "" : "text-quiet"}`}
                  title={c.prefix}
                  aria-current={last ? "page" : undefined}
                >
                  {crumbLabel(c.label)}
                </Link>
              </span>
            );
          })}
        </nav>

        <div className="flex flex-wrap items-center gap-2">
          <RefreshButton onClick={() => load({ soft: true })} busy={loading && listing !== null} />
          {canUpload && <NewFolder prefix={prefix} onOpen={(p) => go(bucket, p)} />}
          {canUpload && (
            <>
              <button type="button" className="btn btn-primary" onClick={() => fileInput.current?.click()}>
                <Icon name="upload" />
                {t("upload")}
              </button>
              <input
                ref={fileInput}
                type="file"
                multiple
                hidden
                onChange={(e) => {
                  const files = Array.from(e.target.files ?? []);
                  e.target.value = "";
                  setSkippedDirs(0);
                  startUploads(files);
                }}
              />
            </>
          )}
        </div>
      </div>

      {/* selection bar */}
      {canDelete && selected.size > 0 && (
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-md bg-accent-soft py-1.5 pr-1.5 pl-4" role="status">
          <span className="text-sm font-medium text-ink">
            {t("selectedN", { n: formatCount(selected.size, lang), size: formatBytes(selectedBytes) })}
          </span>
          <div className="flex gap-2">
            <button type="button" className="btn btn-ghost" onClick={() => setSelected(new Set())}>
              {t("clearSelection")}
            </button>
            <button type="button" className="btn btn-danger" onClick={() => setConfirmBulk(true)}>
              <Icon name="trash" />
              {t("deleteSelected")}
            </button>
          </div>
        </div>
      )}

      <ErrorLine error={actionError ? errorText(actionError, t) : null} />
      {bulkResult && (
        <>
          <SuccessLine message={bulkResult.deleted.length > 0 ? t("deletedN", { n: formatCount(bulkResult.deleted.length, lang) }) : null} />
          {bulkResult.errors.length > 0 && (
            <div className="rounded-md bg-danger-soft px-3 py-2.5 text-sm text-danger" role="alert">
              <p className="flex items-center gap-2 font-medium">
                <Icon name="warning" className="h-4 w-4 shrink-0" />
                {t("deleteFailedN", { n: bulkResult.errors.length })}
              </p>
              <ul className="mt-1.5 max-h-40 space-y-0.5 overflow-y-auto pl-6 font-mono text-xs">
                {bulkResult.errors.map((e) => (
                  <li key={e.key}>
                    {e.key}: {e.error}
                  </li>
                ))}
              </ul>
            </div>
          )}
        </>
      )}
      {skippedDirs > 0 && <Note>{t("foldersSkipped", { n: skippedDirs })}</Note>}

      <UploadPanel />

      {/* listing */}
      <div className="dropzone" {...dropHandlers}>
        {dragging && (
          <div className="dropzone-overlay">
            <span className="flex items-center gap-2">
              <Icon name="upload" className="h-5 w-5" />
              {t("dropToUpload")}{" "}
              <span className="font-mono" translate="no">
                {bucket}/{prefix}
              </span>
            </span>
          </div>
        )}
        <div className="sheet overflow-x-auto">
          {listError ? (
            <div className="p-4">
              <ErrorLine error={errorText(listError, t)} />
            </div>
          ) : listing === null ? (
            <Loading />
          ) : (
            <table className="data-table data-table-dense">
              <thead>
                <tr>
                  {canDelete && (
                    <th scope="col" className="cell-check">
                      <input
                        type="checkbox"
                        aria-label={t("selectAll")}
                        checked={allSelected}
                        ref={(el) => {
                          if (el) el.indeterminate = someSelected;
                        }}
                        disabled={objects.length === 0}
                        onChange={() =>
                          setSelected(allSelected ? new Set() : new Set(objects.map((o) => o.key)))
                        }
                      />
                    </th>
                  )}
                  <th scope="col">{t("name")}</th>
                  <th scope="col" className="text-right">
                    {t("size")}
                  </th>
                  <th scope="col" className="hidden sm:table-cell">
                    {objects.some((o) => o.tier) ? t("tierBackend") : t("backend")}
                  </th>
                  <th scope="col" className="hidden md:table-cell">
                    {t("modified")}
                  </th>
                  <th scope="col" className="hidden md:table-cell">
                    {t("lastRead")}
                  </th>
                </tr>
              </thead>
              <tbody>
                {prefix && (
                  <tr className="row-clickable" onClick={() => go(bucket, parentPrefix(prefix))}>
                    {canDelete && <td />}
                    <td colSpan={5}>
                      <button type="button" className="flex cursor-pointer items-center gap-2 text-sm text-muted hover:text-ink">
                        <Icon name="arrowUp" className="h-4 w-4" />
                        {t("parentFolder")}
                      </button>
                    </td>
                  </tr>
                )}
                {prefixes.map((p) => {
                  const name = childName(p, prefix);
                  const label = name.endsWith("/") ? name.slice(0, -1) : name;
                  return (
                    <tr key={`p:${p}`} className="row-clickable" onClick={() => go(bucket, p)}>
                      {canDelete && <td />}
                      <td colSpan={5}>
                        <Link
                          href={buildPath("objects", { bucket, prefix: p })}
                          onClick={(e) => e.stopPropagation()}
                          className="flex max-w-full items-center gap-2 text-left font-mono text-sm font-medium text-ink no-underline hover:underline hover:underline-offset-4"
                          title={p}
                        >
                          <Icon name="folder" className="h-4 w-4 shrink-0 text-ink-2" />
                          <span className={`truncate ${label ? "" : "text-quiet"}`}>{label || t("emptySegment")}</span>
                          <span className="text-quiet">/</span>
                        </Link>
                      </td>
                    </tr>
                  );
                })}
                {objects.map((o) => {
                  const isSel = selected.has(o.key);
                  const name = childName(o.key, prefix);
                  return (
                    <tr
                      key={`o:${o.key}`}
                      className={`row-clickable ${isSel || detailKey === o.key ? "row-selected" : ""}`}
                      onClick={() => setDetailKey(o.key)}
                    >
                      {canDelete && (
                        <td className="cell-check" onClick={(e) => e.stopPropagation()}>
                          <input
                            type="checkbox"
                            aria-label={`${t("selectRow")} ${name}`}
                            checked={isSel}
                            onChange={() => toggle(o.key)}
                          />
                        </td>
                      )}
                      <td className="max-w-[28rem]">
                        <button
                          type="button"
                          className="flex max-w-full cursor-pointer items-center gap-2 text-left font-mono text-sm text-ink hover:underline hover:underline-offset-4"
                          title={`${o.key}\n${o.content_type}`}
                        >
                          <Icon name="file" className="h-4 w-4 shrink-0 text-quiet" />
                          <span className="truncate">{name || t("emptySegment")}</span>
                        </button>
                      </td>
                      <td className="text-right text-ink-2">
                        <Bytes n={o.size} />
                      </td>
                      <td className="hidden whitespace-nowrap sm:table-cell">
                        <span className="inline-flex items-center gap-2">
                          <TierBadge tier={o.tier} />
                          <span className="font-mono text-xs text-muted" translate="no">
                            {o.backend}
                          </span>
                        </span>
                      </td>
                      <td className="hidden whitespace-nowrap text-muted md:table-cell">
                        <When ms={o.updated_at} />
                      </td>
                      <td className="hidden whitespace-nowrap text-muted md:table-cell">
                        <When ms={o.last_read_at} />
                      </td>
                    </tr>
                  );
                })}
                {listedCount === 0 && (
                  <tr>
                    <td colSpan={canDelete ? 6 : 5} className="py-14! text-center">
                      <p className="text-sm text-ink-2">{t("emptyFolder")}</p>
                      {canUpload && <p className="mt-1 text-sm text-muted">{t("dropHint")}</p>}
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          )}
          {listing && (
            <div className="sheet-foot">
              <span>
                {t("loadedCount", {
                  folders: formatCount(prefixes.length, lang),
                  objects: formatCount(objects.length, lang),
                })}
              </span>
              {hasMore(listing) && (
                <button
                  type="button"
                  className="btn btn-sm"
                  disabled={loading}
                  onClick={() => load({ marker: listing.next_marker })}
                >
                  {loading && <Icon name="refresh" className="spin keep-motion h-4 w-4" />}
                  {t("loadMore")}
                </button>
              )}
            </div>
          )}
        </div>
      </div>

      {detailKey && (
        <ObjectDrawer
          bucket={bucket}
          objKey={detailKey}
          role={role}
          onClose={() => setDetailKey(null)}
          onDeleted={() => {
            setDetailKey(null);
            setSelected((prev) => {
              const next = new Set(prev);
              next.delete(detailKey);
              return next;
            });
            load({ soft: true });
            onMutated();
          }}
        />
      )}

      {confirmBulk && (
        <ConfirmDialog
          title={t("deleteObjectsTitle")}
          target={
            selected.size === 1
              ? [...selected][0]
              : `${t("selectedN", { n: formatCount(selected.size, lang), size: formatBytes(selectedBytes) })}`
          }
          message={t("deleteObjectsWarn")}
          confirmLabel={t("delete")}
          danger
          onCancel={() => setConfirmBulk(false)}
          onConfirm={() => void runBulkDelete()}
        />
      )}

      {pending && (
        <ConfirmDialog
          title={t("overwriteTitle")}
          target={pending.conflicts.length === 1 ? pending.conflicts[0] : `${pending.conflicts[0]} …`}
          message={t("overwriteWarn", { n: pending.conflicts.length })}
          confirmLabel={t("overwrite")}
          danger
          onCancel={() => setPending(null)}
          onConfirm={() => {
            queue.enqueue(bucket, prefix, pending.files);
            setPending(null);
          }}
        />
      )}
    </div>
  );
}

/** "new folder" — navigates into a not-yet-existing prefix so uploads land there. */
function NewFolder({ prefix, onOpen }: { prefix: string; onOpen: (prefix: string) => void }) {
  const { t } = useLang();
  const [open, setOpen] = useState(false);
  const [name, setName] = useState("");
  const target = folderPrefix(prefix, name);

  if (!open) {
    return (
      <button type="button" className="btn" onClick={() => setOpen(true)} title={t("newFolderHint")}>
        <Icon name="folderPlus" />
        {t("newFolder")}
      </button>
    );
  }
  return (
    <form
      className="flex items-center gap-1.5"
      onSubmit={(e) => {
        e.preventDefault();
        if (!target) return;
        onOpen(target);
        setOpen(false);
        setName("");
      }}
    >
      <input
        className="field w-44! font-mono"
        value={name}
        aria-label={t("newFolder")}
        placeholder={t("newFolderPlaceholder")}
        onChange={(e) => setName(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Escape") setOpen(false);
        }}
        title={t("newFolderHint")}
        autoFocus
        spellCheck={false}
      />
      <button className="btn" disabled={!target}>
        {t("open")}
      </button>
      <button type="button" className="btn btn-ghost btn-icon" onClick={() => setOpen(false)} aria-label={t("cancel")}>
        <Icon name="close" />
      </button>
    </form>
  );
}

function UploadPanel() {
  const { t } = useLang();
  const { items, cancel, clearFinished } = useUploadQueue();
  if (items.length === 0) return null;
  const batch = items.filter((i) => i.status !== "rejected" && i.status !== "canceled");
  const done = batch.filter((i) => i.status === "done").length;
  const active = items.some(isActive);

  return (
    <section className="sheet" aria-labelledby="upload-queue-title">
      <div className="flex items-center justify-between gap-2 border-b border-rule py-1.5 pr-1.5 pl-4">
        <h2 id="upload-queue-title" className="flex items-baseline gap-3 text-sm font-medium text-ink">
          {t("uploadQueue")}
          <span className="text-xs font-normal text-muted tabular-nums">
            {done}/{batch.length}
          </span>
          {active && <span className="text-xs font-normal text-muted tabular-nums">{formatPercent(totalProgress(batch))}</span>}
        </h2>
        {items.some((i) => !isActive(i)) && (
          <button type="button" className="btn btn-ghost btn-sm" onClick={clearFinished}>
            {t("clearFinished")}
          </button>
        )}
      </div>
      <ul className="max-h-64 divide-y divide-rule overflow-y-auto">
        {items.map((i) => (
          <UploadRow key={i.id} item={i} onCancel={() => cancel(i.id)} />
        ))}
      </ul>
    </section>
  );
}

function UploadRow({ item, onCancel }: { item: UploadItem; onCancel: () => void }) {
  const { t } = useLang();
  const progress = item.size > 0 ? item.loaded / item.size : item.status === "done" ? 1 : 0;
  const statusText: Record<UploadItem["status"], string> = {
    queued: t("statusQueued"),
    uploading: formatPercent(progress),
    done: t("statusDone"),
    error: t("statusError"),
    canceled: t("statusCanceled"),
    rejected: t("statusRejected"),
  };
  const tone =
    item.status === "done"
      ? "text-ok"
      : item.status === "error" || item.status === "rejected"
        ? "text-danger"
        : item.status === "canceled"
          ? "text-quiet"
          : "text-ink-2";

  return (
    <li className="py-2 pr-1.5 pl-4">
      <div className="flex items-center gap-3 text-xs">
        <span className="min-w-0 flex-1 truncate font-mono text-ink" title={`${item.bucket}/${item.key}`}>
          <span className="text-muted">{item.bucket}/</span>
          {item.key}
        </span>
        <Bytes n={item.size} className="text-muted" />
        <span className={`w-16 text-right font-medium tabular-nums ${tone}`}>{statusText[item.status]}</span>
        {isActive(item) ? (
          <button
            type="button"
            className="btn btn-ghost btn-sm w-[30px] px-0!"
            onClick={onCancel}
            aria-label={t("cancelUpload")}
            title={t("cancelUpload")}
          >
            <Icon name="close" className="h-4 w-4" />
          </button>
        ) : (
          <span className="w-[30px]" aria-hidden />
        )}
      </div>
      {item.status === "uploading" && (
        <div className="mt-1.5">
          <Meter label={item.key} segments={[{ value: progress }]} />
        </div>
      )}
      {item.status === "error" && (
        <p className="mt-1 flex gap-1.5 text-xs text-danger">
          <Icon name="warning" className="h-4 w-4 shrink-0" />
          {errorText(item.error, t)}
        </p>
      )}
      {item.status === "rejected" && (
        <p className="mt-1 flex gap-1.5 text-xs text-danger">
          <Icon name="warning" className="h-4 w-4 shrink-0" />
          {t("tooLargeHint")}
        </p>
      )}
    </li>
  );
}

function ObjectDrawer({
  bucket,
  objKey,
  role,
  onClose,
  onDeleted,
}: {
  bucket: string;
  objKey: string;
  role: Role;
  onClose: () => void;
  onDeleted: () => void;
}) {
  const { t, lang } = useLang();
  const [obj, setObj] = useState<ObjectDetail | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [busy, setBusy] = useState(false);
  const closeRef = useRef(onClose);
  closeRef.current = onClose;
  const asideRef = useRef<HTMLElement>(null);
  const closeKey = useRef<HTMLButtonElement>(null);
  useDialogFocus(asideRef, closeKey);

  useEffect(() => {
    let alive = true;
    setObj(null);
    setError(null);
    api
      .getObject(bucket, objKey)
      .then((o) => alive && setObj(o))
      .catch((e) => alive && setError(e));
    return () => {
      alive = false;
    };
  }, [bucket, objKey]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape" && !document.querySelector("[role=alertdialog]")) closeRef.current();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  const name = objKey.split("/").pop() || objKey;
  const meta = obj ? Object.entries(obj.meta ?? {}) : [];

  return (
    <Overlay>
      <div className="scrim z-[390]" onMouseDown={onClose} aria-hidden />
      <aside ref={asideRef} className="entry drawer" role="dialog" aria-modal="true" aria-labelledby="object-drawer-title">
        <div className="entry-band">
          <div className="min-w-0">
            <p className="text-xs opacity-75">{t("objectDetail")}</p>
            <h2 id="object-drawer-title" className="truncate font-mono text-base font-medium" title={objKey} translate="no">
              {name}
            </h2>
          </div>
          <button ref={closeKey} type="button" className="btn btn-ghost btn-icon" onClick={onClose} aria-label={t("close")}>
            <Icon name="close" />
          </button>
        </div>

        <div className="grow overflow-y-auto overscroll-contain">
          {error ? (
            <div className="p-4">
              <ErrorLine error={errorText(error, t)} />
            </div>
          ) : null}
          {obj === null ? (
            error ? null : <Loading />
          ) : (
            <>
              <div className="cells border-b border-rule">
                <DetailRow label={t("key")} copy={obj.key} wide>
                  <span className="font-mono text-xs break-all" translate="no">
                    {obj.key}
                  </span>
                </DetailRow>
                <DetailRow label={t("size")}>
                  <Bytes n={obj.size} className="font-medium" />
                  <span className="ml-1.5 text-2xs text-muted tabular-nums">{formatCount(obj.size, lang)} B</span>
                </DetailRow>
                <DetailRow label={t("backend")}>
                  <span className="inline-flex items-center gap-2">
                    <TierBadge tier={obj.tier} />
                    <span className="font-mono text-sm" translate="no">
                      {obj.backend}
                    </span>
                  </span>
                </DetailRow>
                <DetailRow label={t("contentType")}>
                  <span className="font-mono text-xs break-all">{obj.content_type || "-"}</span>
                </DetailRow>
                <DetailRow label={t("bucket")}>
                  <span className="font-mono text-xs" translate="no">
                    {obj.bucket || bucket}
                  </span>
                </DetailRow>
                <DetailRow label={t("etag")} copy={obj.etag} wide>
                  <span className="font-mono text-xs break-all text-ink-2">{obj.etag || "-"}</span>
                </DetailRow>
                <DetailRow label={t("sha256")} copy={obj.sha256 || undefined} wide>
                  <span className="font-mono text-xs break-all text-ink-2">{obj.sha256 || "-"}</span>
                </DetailRow>
                <DetailRow label={t("storagePath")} copy={obj.path} wide>
                  <span className="font-mono text-xs break-all text-ink-2" translate="no">
                    {obj.path}
                  </span>
                </DetailRow>
              </div>

              <div className="cells grid-cols-3! border-b border-rule">
                <TimeRow label={t("createdAt")} ms={obj.created_at} />
                <TimeRow label={t("updatedAt")} ms={obj.updated_at} />
                <TimeRow label={t("lastReadAt")} ms={obj.last_read_at} />
              </div>

              <div className="px-4 py-4">
                <h3 className="label mb-2">{t("metadata")}</h3>
                {meta.length === 0 ? (
                  <p className="text-sm text-muted">{t("noMetadata")}</p>
                ) : (
                  <table className="w-full text-xs">
                    <tbody>
                      {meta.map(([k, v]) => (
                        <tr key={k} className="border-b border-rule last:border-b-0">
                          <th scope="row" className="w-2/5 py-1.5 pr-3 text-left align-top font-mono font-normal break-all text-muted">
                            {k}
                          </th>
                          <td className="py-1.5 font-mono break-all">{v}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                )}
              </div>
            </>
          )}
        </div>

        {obj && (
          <div className="flex flex-wrap items-center justify-between gap-2 border-t border-rule px-4 py-3">
            {can(role, "object.delete") ? (
              <button type="button" className="btn btn-danger" disabled={busy} onClick={() => setConfirmDelete(true)}>
                <Icon name="trash" />
                {t("delete")}
              </button>
            ) : (
              <span />
            )}
            <a className="btn btn-primary" href={api.downloadUrl(bucket, obj.key)} download={name} title={t("downloadHint")}>
              <Icon name="download" />
              {t("download")}
            </a>
          </div>
        )}
      </aside>

      {confirmDelete && obj && (
        <ConfirmDialog
          title={t("deleteObject")}
          target={obj.key}
          message={t("deleteObjectWarn")}
          confirmLabel={t("delete")}
          danger
          onCancel={() => setConfirmDelete(false)}
          onConfirm={async () => {
            setConfirmDelete(false);
            setBusy(true);
            try {
              await api.deleteObject(bucket, obj.key);
              onDeleted();
            } catch (e) {
              setError(e);
            } finally {
              setBusy(false);
            }
          }}
        />
      )}
    </Overlay>
  );
}

function DetailRow({
  label,
  copy,
  wide,
  children,
}: {
  label: string;
  copy?: string;
  wide?: boolean;
  children: React.ReactNode;
}) {
  return (
    <div className={wide ? "span-2" : undefined}>
      <div className="mb-1 flex min-h-[30px] items-center justify-between gap-2">
        <p className="label">{label}</p>
        {copy && <CopyButton text={copy} small />}
      </div>
      <div className="text-sm text-ink">{children}</div>
    </div>
  );
}

function TimeRow({ label, ms }: { label: string; ms: number }) {
  return (
    <div>
      <p className="label">{label}</p>
      <p className="mt-1 text-sm text-ink">
        <When ms={ms} />
      </p>
      {ms > 0 && <p className="mt-0.5 font-mono text-2xs text-muted tabular-nums">{formatAbsolute(ms)}</p>}
    </div>
  );
}
