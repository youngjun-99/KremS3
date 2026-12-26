import { useCallback, useEffect, useState } from "react";
import { api, errorText, type Session } from "../api";
import { useLang } from "../i18n";
import { Confirm, EmptyState, ErrorLine, Loading, PageHeader, RefreshButton, When } from "../ui";

/** The caller's own console sessions (GET /api/sessions). */
export function Sessions() {
  const { t } = useLang();
  const [sessions, setSessions] = useState<Session[] | null>(null);
  const [error, setError] = useState<string | null>(null);

  const load = useCallback(() => {
    api
      .listSessions()
      .then((s) => {
        setSessions(s);
        setError(null);
      })
      .catch((e) => setError(errorText(e, t)));
  }, [t]);
  useEffect(load, [load]);

  return (
    <div>
      <PageHeader title={t("sessionsTitle")} desc={t("sessionsDesc")} actions={<RefreshButton onClick={load} />} />

      <ErrorLine error={error} />

      {sessions === null ? (
        error ? null : <Loading />
      ) : sessions.length === 0 ? (
        <EmptyState>{t("sessionsEmpty")}</EmptyState>
      ) : (
        <div className="sheet overflow-x-auto">
          <table className="data-table md:min-w-[680px]">
            <thead>
              <tr>
                <th scope="col">{t("session")}</th>
                <th scope="col">{t("ip")}</th>
                <th scope="col" className="hidden md:table-cell">
                  {t("agent")}
                </th>
                <th scope="col" className="hidden md:table-cell">
                  {t("opened")}
                </th>
                <th scope="col">{t("lastSeen")}</th>
                <th scope="col" className="cell-actions text-right">
                  <span className="sr-only">{t("ops")}</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {sessions.map((s) => (
                <tr key={s.id}>
                  <td className="whitespace-nowrap">
                    <span className="font-mono text-ink-2">{s.id.slice(0, 8)}</span>
                    {s.current && <span className="badge badge-ok ml-2">{t("thisOne")}</span>}
                  </td>
                  <td className="font-mono text-xs text-ink-2">{s.ip || "-"}</td>
                  <td className="hidden max-w-64 truncate text-sm text-muted md:table-cell" title={s.user_agent}>
                    {s.user_agent || "-"}
                  </td>
                  <td className="hidden whitespace-nowrap text-muted md:table-cell">
                    <When ms={s.created_at} />
                  </td>
                  <td className="whitespace-nowrap text-muted">
                    <When ms={s.last_seen_at} />
                  </td>
                  <td className="cell-actions text-right">
                    {!s.current && (
                      <Confirm
                        small
                        danger
                        action={t("revoke")}
                        target={`${s.id.slice(0, 8)} · ${s.ip || "?"}`}
                        message={t("revokeWarn")}
                        onConfirm={async () => {
                          try {
                            await api.revokeSession(s.id);
                            load();
                          } catch (e) {
                            setError(errorText(e, t));
                          }
                        }}
                      />
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}
