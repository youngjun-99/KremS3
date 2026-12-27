import { useEffect, useState } from "react";
import { api, errorText, type User } from "../api";
import { formatAbsolute } from "../format";
import { useLang } from "../i18n";
import { validConsolePassword } from "../password";
import { useTheme, type ThemePref } from "../theme";
import { ErrorLine, Modal, Segmented, SuccessLine } from "../ui";

type AccountTab = "profile" | "password" | "sso" | "prefs";

/**
 * My-account modal opened from the header: profile cards, password change,
 * and language / theme preferences.
 */
export function AccountModal({
  me,
  onClose,
  onChanged,
  onLogout,
}: {
  me: User;
  onClose: () => void;
  onChanged: () => void;
  onLogout: () => void;
}) {
  const { t, lang, setLang } = useLang();
  const { pref, setPref } = useTheme();
  const [tab, setTab] = useState<AccountTab>("profile");
  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState<string | null>(null);

  // name of the provider, "" while unknown or off
  const [sso, setSso] = useState("");
  const [ssoBusy, setSsoBusy] = useState(false);
  const [ssoPassword, setSsoPassword] = useState("");
  useEffect(() => {
    api
      .authMethods()
      .then((r) => setSso(r.sso))
      .catch(() => {});
  }, []);

  // wraps a mutation: clears banners, reports success/error, refreshes /me
  const run = async (fn: () => Promise<unknown>, okMsg: string) => {
    setError(null);
    setSuccess(null);
    try {
      await fn();
      setSuccess(okMsg);
      onChanged();
    } catch (err) {
      setError(errorText(err, t));
      throw err;
    }
  };

  const tabs: { id: AccountTab; label: string }[] = [
    { id: "profile", label: t("accountProfileTab") },
    ...(me.has_password ? [{ id: "password" as const, label: t("accountPasswordTab") }] : []),
    ...(sso ? [{ id: "sso" as const, label: t("ssoTab") }] : []),
    { id: "prefs", label: t("accountPrefsTab") },
  ];

  return (
    <Modal title={t("accountTitle")} onClose={onClose} wide>
      <div className="mb-4">
        <Segmented
          value={tab}
          options={tabs}
          onChange={(id) => {
            setTab(id);
            setError(null);
            setSuccess(null);
          }}
        />
      </div>

      <ErrorLine error={error} />
      <SuccessLine message={success} />

      {tab === "profile" && (
        <div className="space-y-5">
          <dl className="divide-y divide-rule border-y border-rule">
            <EditableCard
              label={t("username")}
              value={me.username}
              mono
              normalize={(v) => v.toLowerCase()}
              onSave={(v) => run(() => api.updateMe({ username: v }), t("accountUpdatedOk"))}
            />
            <EditableCard
              label={t("displayName")}
              value={me.display_name}
              onSave={(v) => run(() => api.updateMe({ display_name: v }), t("accountUpdatedOk"))}
            />
            <InfoCard label={t("role")} value={me.role === "admin" ? t("roleAdmin") : t("roleViewer")} />
            <InfoCard label={t("created")} value={formatAbsolute(me.created_at)} />
            <InfoCard label={t("lastLogin")} value={me.last_login_at ? formatAbsolute(me.last_login_at) : t("never")} />
          </dl>
          <div>
            <button type="button" className="btn btn-danger" onClick={onLogout}>
              {t("signOut")}
            </button>
          </div>
        </div>
      )}

      {tab === "password" && (
        <PasswordForm
          onSubmit={(current, next) => run(() => api.changeMyPassword(current, next), t("passwordChangedOk"))}
        />
      )}

      {tab === "sso" && (
        <div className="space-y-5">
          <div>
            <h3 className="text-base font-medium text-ink">{sso}</h3>
            <p className="mt-1 max-w-[60ch] text-sm text-muted">
              {!me.has_password ? t("ssoOnlyDesc") : me.sso ? t("ssoConnectedDesc") : t("ssoNotConnectedDesc")}
            </p>
          </div>
          {me.has_password && (
            <form
              className="max-w-sm space-y-4"
              onSubmit={async (e) => {
                e.preventDefault();
                setSsoBusy(true);
                setError(null);
                setSuccess(null);
                try {
                  if (!me.sso) {
                    window.location.assign((await api.linkSso(ssoPassword)).url);
                    return; // stays busy until the browser has left
                  }
                  await api.unlinkSso();
                  setSuccess(t("ssoDisconnectedOk"));
                  onChanged();
                } catch (err) {
                  setError(errorText(err, t));
                }
                setSsoPassword("");
                setSsoBusy(false);
              }}
            >
              {!me.sso && (
                <div>
                  <label className="label mb-1.5 block" htmlFor="sso-password">
                    {t("currentPassword")}
                  </label>
                  <input
                    id="sso-password"
                    className="field"
                    type="password"
                    value={ssoPassword}
                    onChange={(e) => setSsoPassword(e.target.value)}
                    autoComplete="current-password"
                    required
                  />
                </div>
              )}
              <button
                type="submit"
                className={`btn ${me.sso ? "" : "btn-primary"}`}
                disabled={ssoBusy || (!me.sso && !ssoPassword)}
              >
                {me.sso ? t("ssoDisconnect") : t("ssoConnect")}
              </button>
            </form>
          )}
        </div>
      )}

      {tab === "prefs" && (
        <div className="space-y-5">
          <div>
            <p className="label mb-2">{t("language")}</p>
            <Segmented
              value={lang}
              options={[
                { id: "ko", label: "한국어" },
                { id: "en", label: "English" },
              ]}
              onChange={setLang}
            />
          </div>
          <div>
            <p className="label mb-2">{t("theme")}</p>
            <Segmented<ThemePref>
              value={pref}
              options={[
                { id: "system", label: t("themeSystem") },
                { id: "light", label: t("themeLight") },
                { id: "dark", label: t("themeDark") },
              ]}
              onChange={setPref}
            />
          </div>
        </div>
      )}
    </Modal>
  );
}

function InfoCard({ label, value, mono }: { label: string; value: string; mono?: boolean }) {
  return (
    <div className="grid min-h-12 grid-cols-[8rem_minmax(0,1fr)] items-center gap-3 py-2">
      <dt className="text-sm text-muted">{label}</dt>
      <dd className={`truncate text-sm text-ink ${mono ? "font-mono" : ""}`}>{value || "-"}</dd>
    </div>
  );
}

/** Value card with an inline edit form behind an "edit" link. */
function EditableCard({
  label,
  value,
  mono,
  normalize = (v) => v,
  onSave,
}: {
  label: string;
  value: string;
  mono?: boolean;
  normalize?: (v: string) => string;
  onSave: (value: string) => Promise<void>;
}) {
  const { t } = useLang();
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState(value);
  const [busy, setBusy] = useState(false);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    try {
      await onSave(normalize(draft.trim()));
      setEditing(false);
    } catch {
      // error surfaced by the modal banner
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="grid min-h-12 grid-cols-[8rem_minmax(0,1fr)] items-center gap-3 py-2">
      <dt className="text-sm text-muted">{label}</dt>
      {!editing ? (
        <dd className="flex min-w-0 items-center justify-between gap-2">
          <span className={`truncate text-sm text-ink ${mono ? "font-mono" : ""}`}>{value || "-"}</span>
          <button
            type="button"
            className="btn btn-sm"
            onClick={() => {
              setDraft(value);
              setEditing(true);
            }}
          >
            {t("edit")}
          </button>
        </dd>
      ) : (
        <dd className="min-w-0">
          <form onSubmit={submit} className="flex flex-wrap items-center gap-2">
            <input
              className={`field min-w-0 flex-1 ${mono ? "font-mono" : ""}`}
              value={draft}
              onChange={(e) => setDraft(e.target.value)}
              aria-label={label}
              autoCapitalize="none"
              autoCorrect="off"
              spellCheck={false}
              autoFocus
            />
            <button type="submit" className="btn btn-primary" disabled={busy}>
              {busy ? t("saving") : t("save")}
            </button>
            <button type="button" className="btn" onClick={() => setEditing(false)}>
              {t("cancel")}
            </button>
          </form>
        </dd>
      )}
    </div>
  );
}

function PasswordForm({ onSubmit }: { onSubmit: (current: string, next: string) => Promise<void> }) {
  const { t } = useLang();
  const [current, setCurrent] = useState("");
  const [next, setNext] = useState("");
  const [confirm, setConfirm] = useState("");
  const [mismatch, setMismatch] = useState(false);
  const [busy, setBusy] = useState(false);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (next !== confirm) {
      setMismatch(true);
      return;
    }
    setMismatch(false);
    setBusy(true);
    try {
      await onSubmit(current, next);
      setCurrent("");
      setNext("");
      setConfirm("");
    } catch {
      // error surfaced by the modal banner
    } finally {
      setBusy(false);
    }
  };

  return (
    <form onSubmit={submit} className="max-w-sm space-y-4">
      {mismatch && <ErrorLine error={t("passwordMismatch")} />}
      <div>
        <label className="label mb-1.5 block" htmlFor="pw-current">
          {t("currentPassword")}
        </label>
        <input
          id="pw-current"
          className="field"
          type="password"
          value={current}
          onChange={(e) => setCurrent(e.target.value)}
          autoComplete="current-password"
          required
        />
      </div>
      <div>
        <label className="label mb-1.5 block" htmlFor="pw-new">
          {t("newPassword")}
        </label>
        <input
          id="pw-new"
          className="field"
          type="password"
          value={next}
          onChange={(e) => setNext(e.target.value)}
          autoComplete="new-password"
          minLength={8}
          required
        />
        <p className="mt-1.5 text-xs text-muted">{t("minChars")}</p>
      </div>
      <div>
        <label className="label mb-1.5 block" htmlFor="pw-confirm">
          {t("confirmPassword")}
        </label>
        <input
          id="pw-confirm"
          className="field"
          type="password"
          value={confirm}
          onChange={(e) => setConfirm(e.target.value)}
          autoComplete="new-password"
          required
        />
      </div>
      <button type="submit" className="btn btn-primary" disabled={busy || !current || !validConsolePassword(next) || !confirm}>
        {busy ? t("saving") : t("changePassword")}
      </button>
    </form>
  );
}
