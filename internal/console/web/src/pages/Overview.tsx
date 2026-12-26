import { useCallback, useEffect, useRef, useState } from "react";
import { api, errorText, type Backend, type BackendSettings, type BucketInfo, type Drain, type Overview as OverviewData, type Role } from "../api";
import { formatBytes, formatCompact, formatCount, formatDuration, formatPercent, formatRelative, meterLevel, ratio } from "../format";
import { useLang } from "../i18n";
import { Link } from "../nav";
import { can } from "../permissions";
import { buildPath } from "../route";
import { Bytes, ConfirmDialog, ErrorLine, Loading, Meter, PageHeader, RefreshButton, TierBadge, useNow, When } from "../ui";
import { BackendModal } from "./BackendModal";

const REFRESH_MS = 30_000;

export function Overview({ role }: { role: Role }) {
  const { t, lang } = useLang();
  const canManage = can(role, "backend.manage");
  // undefined: closed, "new": adding, settings: editing that backend
  const [editing, setEditing] = useState<BackendSettings | "new" | undefined>(undefined);
  const [editError, setEditError] = useState<unknown>(null);
  const openEditor = (name: string) => {
    setEditError(null);
    api
      .listBackends()
      .then((list) => setEditing(list.find((b) => b.name === name)))
      .catch(setEditError);
  };
  const [draining, setDraining] = useState<string | null>(null); // asking whether to empty this backend
  const [data, setData] = useState<OverviewData | null>(null);
  const [buckets, setBuckets] = useState<BucketInfo[] | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const [loadedAt, setLoadedAt] = useState(0);
  const alive = useRef(true);

  const load = useCallback(async () => {
    setBusy(true);
    try {
      const [o, b] = await Promise.all([api.overview(), api.listBuckets()]);
      if (!alive.current) return;
      setData(o);
      setBuckets(b);
      setError(null);
      setLoadedAt(Date.now());
    } catch (e) {
      if (alive.current) setError(e);
    } finally {
      if (alive.current) setBusy(false);
    }
  }, []);

  const setDrain = (name: string, on: boolean) => {
    setDraining(null);
    setEditError(null);
    (on ? api.startDrain(name) : api.cancelDrain(name)).then(() => load()).catch(setEditError);
  };

  useEffect(() => {
    alive.current = true;
    void load();
    // live dashboard: refresh while the tab is visible
    const timer = setInterval(() => {
      if (document.visibilityState === "visible") void load();
    }, REFRESH_MS);
    return () => {
      alive.current = false;
      clearInterval(timer);
    };
  }, [load]);

  return (
    <div>
      <PageHeader
        title={t("overviewTitle")}
        desc={t("overviewDesc")}
        actions={
          <>
            {loadedAt > 0 && (
              <span className="text-xs text-muted">
                {lang === "ko" ? (
                  <>
                    <When ms={loadedAt} /> {t("updated")}
                  </>
                ) : (
                  <>
                    {t("updated")} <When ms={loadedAt} />
                  </>
                )}
              </span>
            )}
            <RefreshButton onClick={() => void load()} busy={busy} />
          </>
        }
      />

      <ErrorLine error={error ? errorText(error, t) : editError ? errorText(editError, t) : null} />

      {data === null ? (
        error ? null : (
          <div className="sheet">
            <Loading />
          </div>
        )
      ) : (
        <div className="space-y-10">
          <SummaryRow data={data} buckets={buckets} />

          <section aria-labelledby="backends-title">
            <div className="mb-3 flex flex-wrap items-end justify-between gap-3">
              <h2 id="backends-title" className="section-title">
                {t("backends")}
              </h2>
              {canManage && (data.backends ?? []).length > 0 && (
                <button type="button" className="btn btn-primary" onClick={() => setEditing("new")}>
                  {t("addBackend")}
                </button>
              )}
            </div>
            {(data.backends ?? []).length === 0 ? (
              <div className="sheet px-6 py-14 text-center">
                <p className="mx-auto max-w-[46ch] text-sm text-ink-2">{canManage ? t("noBackendsAdmin") : t("noBackends")}</p>
                {canManage && (
                  <button type="button" className="btn btn-primary mt-5" onClick={() => setEditing("new")}>
                    {t("addBackend")}
                  </button>
                )}
              </div>
            ) : (
              <div className="sheet">
                <div className="ledger-head" aria-hidden>
                  <span>{t("backend")}</span>
                  <span>{t("storage")}</span>
                  <span>{t("requests")}</span>
                  <span>{t("traffic")}</span>
                </div>
                <ul>
                  {shelfOrder(data.backends ?? []).map((b) => (
                    <ShelfRow
                      key={b.name}
                      b={b}
                      onEdit={canManage ? () => openEditor(b.name) : undefined}
                      onDrain={canManage ? (on) => (on ? setDraining(b.name) : setDrain(b.name, false)) : undefined}
                      canDrain={(data.backends ?? []).some((o) => o.name !== b.name && !o.drain)}
                    />
                  ))}
                </ul>
              </div>
            )}
            {data.tiering.enabled && <TieringLine tiering={data.tiering} />}
          </section>

          {buckets && buckets.length > 0 && <BucketsTable buckets={buckets} />}
        </div>
      )}

      {draining !== null && (
        <ConfirmDialog
          title={t("drainTitle")}
          target={draining}
          message={t("drainWarn")}
          confirmLabel={t("drainStart")}
          onCancel={() => setDraining(null)}
          onConfirm={() => setDrain(draining, true)}
        />
      )}

      {editing !== undefined && (
        <BackendModal
          initial={editing === "new" ? undefined : editing}
          onClose={() => setEditing(undefined)}
          onSaved={() => void load()}
        />
      )}
    </div>
  );
}

/** Hot shelf on top, as in the mark; config order within a tier. */
function shelfOrder(backends: Backend[]): Backend[] {
  return [...backends.filter((b) => b.tier === "hot"), ...backends.filter((b) => b.tier !== "hot")];
}

function TieringLine({ tiering }: { tiering: OverviewData["tiering"] }) {
  const { t, lang } = useLang();
  const now = Math.max(useNow(), Date.now());
  if (tiering.error) return <p className="mt-3 text-xs text-danger">{t("tieringFailed", { error: tiering.error })}</p>;
  return (
    <p className="mt-3 text-xs text-muted">
      {tiering.ran_at === 0
        ? t("tieringNever")
        : t("tieringLast", {
            when: formatRelative(tiering.ran_at, now, lang),
            demoted: formatCount(tiering.demoted, lang),
            promoted: formatCount(tiering.promoted, lang),
          })}
    </p>
  );
}

function DrainStatus({ drain }: { drain: Drain }) {
  const { t, lang } = useLang();
  const state =
    drain.state === "drained"
      ? t("drainDone")
      : drain.objects > 0
        ? t("drainActive", { n: formatCount(drain.objects, lang) })
        : t("drainWaiting", { uploads: formatCount(drain.uploads, lang), jobs: formatCount(drain.jobs, lang) });
  const why =
    drain.last_error === "no_space" ? t("drainNoSpace") : drain.last_error === "no_requests" ? t("drainNoRequests") : drain.last_error;
  return (
    <div className="mt-2 text-xs" role="status">
      <p className="font-medium text-ink">{state}</p>
      <p className="text-muted">{t("drainMoved", { n: formatCount(drain.moved_objects, lang), size: formatBytes(drain.moved_bytes) })}</p>
      {why && <p className="mt-1 break-words text-warn">{why}</p>}
    </div>
  );
}

function SummaryRow({ data, buckets }: { data: OverviewData; buckets: BucketInfo[] | null }) {
  const { t, lang } = useLang();
  const now = useNow();
  const uptime = Math.max(0, Math.max(now, Date.now()) - data.started_at);
  const totalObjects = buckets?.reduce((a, b) => a + b.object_count, 0) ?? 0;
  const totalBytes = buckets?.reduce((a, b) => a + b.bytes, 0) ?? 0;
  const deadJobs = data.jobs.dead > 0;

  return (
    <div className="sheet stat-strip">
      <section aria-labelledby="stat-jobs">
        <div className="flex items-baseline justify-between gap-3">
          <h2 id="stat-jobs" className="label">
            {t("jobQueue")}
          </h2>
          <Link href={buildPath("jobs")} className="text-xs font-medium text-ink-2 underline decoration-rule-strong underline-offset-4 hover:decoration-ink">
            {t("viewJobs")}
          </Link>
        </div>
        <dl className="mt-3 flex gap-8">
          <div className="flex flex-col-reverse">
            <dt className="text-xs text-muted">{t("queued")}</dt>
            <dd>
              <Link href={buildPath("jobs", { state: "queued" })} className="figure text-2xl hover:underline hover:decoration-2 hover:underline-offset-4">
                {formatCount(data.jobs.queued, lang)}
              </Link>
            </dd>
          </div>
          <div className="flex flex-col-reverse">
            <dt className={`text-xs ${deadJobs ? "font-medium text-danger" : "text-muted"}`}>{t("dead")}</dt>
            <dd>
              <Link href={buildPath("jobs", { state: "dead" })} className={`figure text-2xl hover:underline hover:decoration-2 hover:underline-offset-4 ${deadJobs ? "text-danger" : ""}`}>
                {formatCount(data.jobs.dead, lang)}
              </Link>
            </dd>
          </div>
        </dl>
      </section>

      <section aria-labelledby="stat-uploads">
        <div className="flex items-baseline justify-between gap-3">
          <h2 id="stat-uploads" className="label">
            {t("multipartUploads")}
          </h2>
          <Link href={buildPath("uploads")} className="text-xs font-medium text-ink-2 underline decoration-rule-strong underline-offset-4 hover:decoration-ink">
            {t("viewUploads")}
          </Link>
        </div>
        <dl className="mt-3 flex gap-8">
          <div className="flex flex-col-reverse">
            <dt className="text-xs text-muted">{t("inProgress")}</dt>
            <dd>
              <Link href={buildPath("uploads")} className="figure text-2xl hover:underline hover:decoration-2 hover:underline-offset-4">
                {formatCount(data.uploads.in_progress, lang)}
              </Link>
            </dd>
          </div>
          <div className="flex flex-col-reverse">
            <dt className="text-xs text-muted">{t("uploadedParts")}</dt>
            <dd className="figure text-2xl">
              <Bytes n={data.uploads.bytes} />
            </dd>
          </div>
        </dl>
      </section>

      <section aria-labelledby="stat-buckets">
        <div className="flex items-baseline justify-between gap-3">
          <h2 id="stat-buckets" className="label">
            {t("buckets")}
          </h2>
          <span className="text-xs text-muted tabular-nums">{(data.buckets ?? []).length}</span>
        </div>
        <dl className="mt-3">
          <div className="flex flex-col-reverse">
            <dt className="text-xs text-muted">{t("objectsCount", { n: formatCount(totalObjects, lang) })}</dt>
            <dd className="figure text-2xl">
              <Bytes n={totalBytes} />
            </dd>
          </div>
        </dl>
      </section>

      <section aria-labelledby="stat-system">
        <h2 id="stat-system" className="label">
          {t("system")}
        </h2>
        <dl className="mt-3 grid grid-cols-[auto_minmax(0,1fr)] gap-x-6 gap-y-1.5 text-sm">
          <dt className="text-muted">{t("version")}</dt>
          <dd className="truncate font-mono text-ink">{data.version || "-"}</dd>
          <dt className="text-muted">{t("database")}</dt>
          <dd className="text-ink">{data.database === "mysql" ? "MySQL" : "SQLite"}</dd>
          <dt className="text-muted">{t("uptime")}</dt>
          <dd className="text-ink" title={t("startedAt", { when: new Date(data.started_at).toLocaleString(lang === "ko" ? "ko-KR" : "en-US") })}>
            {formatDuration(uptime, lang)}
          </dd>
        </dl>
      </section>
    </div>
  );
}

/** One backend on the ledger: what it stores and spends against its free-tier ceiling. */
function ShelfRow({
  b,
  onEdit,
  onDrain,
  canDrain,
}: {
  b: Backend;
  onEdit?: () => void;
  onDrain?: (on: boolean) => void;
  canDrain: boolean; // another backend can take its objects
}) {
  const { t, lang } = useLang();
  const used = ratio(b.used_bytes, b.quota_bytes);
  const live = ratio(b.object_bytes, b.quota_bytes);
  const other = Math.max(0, b.used_bytes - b.object_bytes);
  const level = meterLevel(used);
  const drainLabel = t(!b.drain ? "drainStart" : b.drain.state === "drained" ? "drainReuse" : "drainCancel");
  const levelText = level === "danger" ? "text-danger" : level === "warn" ? "text-warn" : "text-ink-2";

  return (
    <li className="ledger-row">
      {/* the shelf */}
      <div className="min-w-0">
        <TierBadge tier={b.tier} />
        <h3 className={`truncate font-mono text-base font-medium text-ink ${b.tier ? "mt-1.5" : ""}`} translate="no">
          {b.name}
        </h3>
        <p className="mt-0.5 truncate font-mono text-xs text-ink-2" title={b.bucket} translate="no">
          {b.bucket}
        </p>
        <p className="truncate font-mono text-xs text-muted" title={b.endpoint} translate="no">
          {hostOf(b.endpoint)}
        </p>
        {b.source === "file" && <p className="mt-2 text-xs text-muted">{t("backendFromFile")}</p>}
        {b.drain && <DrainStatus drain={b.drain} />}
        <div className="mt-2 flex flex-wrap gap-2 empty:hidden">
          {b.source !== "file" && onEdit && (
            <button type="button" className="btn btn-sm" onClick={onEdit} aria-label={`${b.name} ${t("edit")}`}>
              {t("edit")}
            </button>
          )}
          {onDrain && (b.drain || canDrain) && (
            <button
              type="button"
              className="btn btn-sm"
              onClick={() => onDrain(!b.drain)}
              aria-label={`${b.name} ${drainLabel}`}
            >
              {drainLabel}
            </button>
          )}
        </div>
      </div>

      {/* storage against the quota */}
      <div className="min-w-0">
        <span className="ledger-cell-label">{t("storage")}</span>
        <div className="mb-2 flex items-baseline justify-between gap-3">
          <p className="min-w-0 truncate">
            <Bytes n={b.used_bytes} className="figure text-lg text-ink" />{" "}
            <span className="text-xs text-muted">
              {b.quota_bytes > 0 ? t("ofQuota", { quota: formatBytes(b.quota_bytes) }) : t("noQuota")}
            </span>
          </p>
          <span className={`figure text-sm ${levelText}`}>{formatPercent(used)}</span>
        </div>
        <Meter
          large
          tier={b.tier}
          label={`${b.name} ${t("storage")}`}
          segments={
            used === null
              ? []
              : [
                  { value: live ?? 0, level },
                  { value: Math.max(0, used - (live ?? 0)), level, soft: true },
                ]
          }
        />
        <ul className="mt-2 space-y-1 text-xs text-muted">
          <li className="flex items-center gap-2">
            <span className="swatch" data-tier={b.tier} aria-hidden />
            <span className="min-w-0">
              {t("liveObjects")} <Bytes n={b.object_bytes} className="text-ink" /> ({t("objectsCount", { n: formatCount(b.object_count, lang) })})
            </span>
          </li>
          {other > 0 && (
            <li className="flex items-center gap-2" title={t("inFlightHint")}>
              <span className="swatch soft" data-tier={b.tier} aria-hidden />
              <span className="min-w-0">
                {t("inFlight")} <Bytes n={other} className="text-ink" />
              </span>
            </li>
          )}
        </ul>
      </div>

      {/* request pools for this period */}
      <div className="min-w-0">
        <span className="ledger-cell-label">{t("requests")}</span>
        <ul className="space-y-3">
          {(b.pools ?? []).map((p) => {
            const r = ratio(p.used, p.limit);
            const lv = meterLevel(r);
            return (
              <li key={p.name}>
                <div className="mb-1.5 flex items-baseline justify-between gap-3 text-xs">
                  <span className="truncate font-mono text-ink" translate="no">
                    {p.name}
                  </span>
                  <span
                    className="whitespace-nowrap text-muted tabular-nums"
                    title={`${formatCount(p.used, lang)} / ${p.limit > 0 ? formatCount(p.limit, lang) : t("unlimited")}`}
                  >
                    <span className="text-ink">{formatCount(p.used, lang)}</span> / {p.limit > 0 ? formatCompact(p.limit, lang) : t("unlimited")}
                    <span
                      className={`ml-3 inline-block w-9 text-right ${lv === "danger" ? "text-danger" : lv === "warn" ? "text-warn" : "text-ink-2"}`}
                    >
                      {formatPercent(r)}
                    </span>
                  </span>
                </div>
                <Meter tier={b.tier} label={`${b.name} ${p.name}`} segments={r === null ? [] : [{ value: r, level: lv }]} />
              </li>
            );
          })}
        </ul>
        <p className="mt-2 text-xs text-muted">{t("periodLabel", { period: b.period })}</p>
      </div>

      {/* traffic this period */}
      <div className="min-w-0">
        <span className="ledger-cell-label">{t("traffic")}</span>
        <dl className="grid grid-cols-2 gap-x-4 gap-y-2 lg:grid-cols-1">
          <div>
            <dt className="text-xs text-muted">{t("ingress")}</dt>
            <dd className="figure text-sm text-ink">
              <Bytes n={b.ingress_bytes} />
            </dd>
          </div>
          <div>
            <dt className="text-xs text-muted">{t("egress")}</dt>
            <dd className="figure text-sm text-ink">
              <Bytes n={b.egress_bytes} />
            </dd>
          </div>
        </dl>
      </div>
    </li>
  );
}

function BucketsTable({ buckets }: { buckets: BucketInfo[] }) {
  const { t, lang } = useLang();
  return (
    <section aria-labelledby="buckets-title">
      <h2 id="buckets-title" className="section-title">
        {t("buckets")}
      </h2>
      <p className="mt-1 mb-3 text-sm text-muted">{t("bucketsDesc")}</p>
      <div className="sheet overflow-x-auto">
        <table className="data-table">
          <thead>
            <tr>
              <th scope="col">{t("bucket")}</th>
              <th scope="col" className="text-right">
                {t("objectsTitle")}
              </th>
              <th scope="col" className="text-right">
                {t("size")}
              </th>
              <th scope="col" className="text-right">
                <span className="sr-only">{t("ops")}</span>
              </th>
            </tr>
          </thead>
          <tbody>
            {buckets.map((b) => (
              <tr key={b.name}>
                <td className="font-mono font-medium text-ink" translate="no">
                  {b.name}
                </td>
                <td className="text-right text-ink-2 tabular-nums">{formatCount(b.object_count, lang)}</td>
                <td className="text-right text-ink-2">
                  <Bytes n={b.bytes} />
                </td>
                <td className="text-right">
                  <Link href={buildPath("objects", { bucket: b.name })} className="btn btn-sm">
                    {t("browse")}
                  </Link>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </section>
  );
}

function hostOf(endpoint: string): string {
  try {
    return new URL(endpoint).host;
  } catch {
    return endpoint;
  }
}
