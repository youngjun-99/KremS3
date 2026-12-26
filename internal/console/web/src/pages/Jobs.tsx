import { useCallback, useEffect, useRef, useState } from "react";
import { api, errorText, JOB_PAGE_SIZE, type Job, type JobPage, type JobState, type Role } from "../api";
import { formatCount } from "../format";
import { useLang } from "../i18n";
import { Link, useNav } from "../nav";
import { can } from "../permissions";
import { buildPath } from "../route";
import { Icon } from "../icons";
import { Bytes, Confirm, EmptyState, ErrorLine, Loading, Note, PageHeader, RefreshButton, When } from "../ui";

/** Delete / abort-upload job queue: queued and dead (jobs_dead) tabs. */
export function Jobs({ role }: { role: Role }) {
  const { t, lang } = useLang();
  const { route } = useNav();
  const state: JobState = route.params.state === "dead" ? "dead" : "queued";
  // the offset belongs to one tab; switching tabs starts at the first page
  const [pager, setPager] = useState<{ state: JobState; offset: number }>({ state, offset: 0 });
  const offset = pager.state === state ? pager.offset : 0;
  const setOffset = (n: number) => setPager({ state, offset: n });
  const [page, setPage] = useState<JobPage | null>(null);
  const [totals, setTotals] = useState<Partial<Record<JobState, number>>>({});
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const reqId = useRef(0);

  const load = useCallback(() => {
    const id = ++reqId.current;
    setBusy(true);
    const other: JobState = state === "dead" ? "queued" : "dead";
    Promise.all([api.listJobs(state, offset), api.listJobs(other, 0, 1).catch(() => null)])
      .then(([p, o]) => {
        if (id !== reqId.current) return;
        setPage(p);
        setError(null);
        setTotals((prev) => ({ ...prev, [state]: p.total, ...(o ? { [other]: o.total } : {}) }));
      })
      .catch((e) => {
        if (id === reqId.current) setError(e);
      })
      .finally(() => {
        if (id === reqId.current) setBusy(false);
      });
  }, [state, offset]);

  useEffect(() => {
    setPage(null);
    load();
  }, [load]);

  const tabs: { id: JobState; label: string }[] = [
    { id: "queued", label: t("jobsQueued") },
    { id: "dead", label: t("jobsDead") },
  ];
  const items = page?.items ?? [];
  const total = page?.total ?? 0;

  // discarding the last row of a later page leaves it empty — step back
  useEffect(() => {
    if (page && page.items.length === 0 && offset > 0) {
      setPager({ state, offset: Math.max(0, offset - JOB_PAGE_SIZE) });
    }
  }, [page, offset, state]);

  return (
    <div>
      <PageHeader title={t("jobsTitle")} desc={t("jobsDesc")} actions={<RefreshButton onClick={load} busy={busy} />} />

      <nav className="subtabs mb-5" aria-label={t("navJobStates")}>
        {tabs.map(({ id, label }) => (
          <Link
            key={id}
            href={buildPath("jobs", { state: id === "queued" ? undefined : id })}
            className="subtab"
            aria-current={state === id ? "page" : undefined}
          >
            {label}
            {totals[id] !== undefined && (
              <span className={`count ${id === "dead" && (totals[id] ?? 0) > 0 ? "is-danger" : ""}`}>
                {formatCount(totals[id]!, lang)}
              </span>
            )}
          </Link>
        ))}
      </nav>

      {state === "dead" && (
        <Note>
          {t("deadNote")}
          {can(role, "job.discard") && (
            <>
              {" "}
              {t("retryJob")}: {t("retryWarn")}
            </>
          )}
        </Note>
      )}
      <ErrorLine error={error ? errorText(error, t) : null} />

      {page === null ? (
        error ? null : <Loading />
      ) : items.length === 0 ? (
        <EmptyState>{state === "dead" ? t("noJobsDead") : t("noJobsQueued")}</EmptyState>
      ) : (
        <div className="sheet overflow-x-auto">
          <table className="data-table data-table-dense min-w-[860px]">
            <thead>
              <tr>
                <th scope="col">#</th>
                <th scope="col">{t("kind")}</th>
                <th scope="col">{t("backend")}</th>
                <th scope="col">{t("path")}</th>
                <th scope="col" className="text-right">
                  {t("bytes")}
                </th>
                <th scope="col" className="text-right">
                  {t("attempts")}
                </th>
                <th scope="col">{state === "dead" ? t("diedAt") : t("nextRun")}</th>
                <th scope="col">{t("lastError")}</th>
                {state === "dead" && can(role, "job.discard") && (
                  <th scope="col" className="cell-actions text-right">
                    <span className="sr-only">{t("ops")}</span>
                  </th>
                )}
              </tr>
            </thead>
            <tbody>
              {items.map((j) => (
                <JobRow key={j.id} job={j} state={state} role={role} onChanged={load} onError={setError} />
              ))}
            </tbody>
          </table>
          <div className="sheet-foot">
            <span className="tabular-nums">
              {t("pageOf", {
                from: formatCount(offset + 1, lang),
                to: formatCount(offset + items.length, lang),
                total: formatCount(total, lang),
              })}
            </span>
            {total > JOB_PAGE_SIZE && (
              <span className="flex gap-2">
                <button
                  type="button"
                  className="btn btn-sm"
                  disabled={offset === 0 || busy}
                  onClick={() => setOffset(Math.max(0, offset - JOB_PAGE_SIZE))}
                >
                  <Icon name="chevronLeft" />
                  {t("prev")}
                </button>
                <button
                  type="button"
                  className="btn btn-sm"
                  disabled={offset + items.length >= total || busy}
                  onClick={() => setOffset(offset + JOB_PAGE_SIZE)}
                >
                  {t("next")}
                  <Icon name="chevronRight" />
                </button>
              </span>
            )}
          </div>
        </div>
      )}
    </div>
  );
}

function JobRow({
  job,
  state,
  role,
  onChanged,
  onError,
}: {
  job: Job;
  state: JobState;
  role: Role;
  onChanged: () => void;
  onError: (e: unknown) => void;
}) {
  const { t, lang } = useLang();
  const [expanded, setExpanded] = useState(false);
  const [busy, setBusy] = useState(false);
  const long = job.last_error.length > 80 || job.last_error.includes("\n");

  const act = async (fn: () => Promise<void>) => {
    setBusy(true);
    try {
      await fn();
    } catch (e) {
      onError(e);
    } finally {
      setBusy(false);
      onChanged();
    }
  };

  return (
    <tr className="align-top">
      <td className="font-mono text-xs text-quiet">{job.id}</td>
      <td>
        <span className="badge font-mono">{job.kind}</span>
      </td>
      <td className="font-mono text-xs text-muted">{job.backend}</td>
      <td className="max-w-[13rem]">
        <span className="block truncate font-mono text-xs" title={job.path}>
          {job.path}
        </span>
      </td>
      <td className="text-right text-ink-2">{job.bytes > 0 ? <Bytes n={job.bytes} /> : <span className="text-quiet">-</span>}</td>
      <td className={`text-right tabular-nums ${job.attempts > 0 ? "text-warn" : "text-muted"}`}>
        {formatCount(job.attempts, lang)}
      </td>
      <td className="whitespace-nowrap text-muted">
        <When ms={state === "dead" ? job.died_at : job.next_at} />
      </td>
      <td className="max-w-[16rem]">
        {job.last_error ? (
          <div className="text-xs text-danger">
            <p className={`font-mono ${expanded ? "break-words whitespace-pre-wrap" : "truncate"}`} title={expanded ? undefined : job.last_error}>
              {job.last_error}
            </p>
            {long && (
              <button
                type="button"
                className="mt-1 cursor-pointer text-xs font-medium text-ink-2 underline decoration-rule-strong underline-offset-4 hover:decoration-ink"
                onClick={() => setExpanded((v) => !v)}
              >
                {expanded ? t("showLess") : t("showMore")}
              </button>
            )}
          </div>
        ) : (
          <span className="text-quiet">-</span>
        )}
      </td>
      {state === "dead" && can(role, "job.discard") && (
        <td className="cell-actions text-right whitespace-nowrap">
          <span className="inline-flex gap-1.5">
            <button
              type="button"
              className="btn btn-sm"
              disabled={busy}
              title={t("retryWarn")}
              onClick={() => void act(() => api.retryJob(job.id))}
            >
              {t("retryJob")}
            </button>
            <Confirm
              small
              danger
              action={t("discard")}
              title={t("discardTitle")}
              target={`#${job.id} ${job.kind} · ${job.backend}:${job.path}`}
              message={t("discardWarn")}
              disabled={busy}
              onConfirm={() => act(() => api.discardJob(job.id))}
            />
          </span>
        </td>
      )}
    </tr>
  );
}
