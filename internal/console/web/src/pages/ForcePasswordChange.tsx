import { useState } from "react";
import { api, errorText, type User } from "../api";
import { useLang } from "../i18n";
import { validConsolePassword } from "../password";
import { ErrorLine, Field } from "../ui";
import { AuthShell } from "./AuthShell";

/**
 * Full-screen gate shown while must_change_password is set (e.g. the
 * bootstrap admin/admin account). The server answers every other endpoint
 * with 403 password_change_required until a new password is chosen.
 */
export function ForcePasswordChange({
  user,
  onDone,
  onLogout,
}: {
  user: User;
  onDone: () => void;
  onLogout: () => void;
}) {
  const { t } = useLang();
  const [current, setCurrent] = useState("");
  const [next, setNext] = useState("");
  const [confirm, setConfirm] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (next !== confirm) {
      setError(t("passwordMismatch"));
      return;
    }
    setBusy(true);
    setError(null);
    try {
      await api.changeMyPassword(current, next);
      onDone();
    } catch (err) {
      setError(errorText(err, t));
      setBusy(false);
    }
  };

  return (
    <AuthShell>
      <form onSubmit={submit} aria-labelledby="force-title">
        <h1 id="force-title" className="page-title">
          {t("forceTitle")}
        </h1>
        <p className="mt-1 mb-6 text-sm text-muted"><span className="font-mono text-ink">{user.username}</span>: {t("forceDesc")}</p>
        <ErrorLine error={error} />
        <Field label={t("currentPassword")}>
          <input
            className="field"
            type="password"
            value={current}
            onChange={(e) => setCurrent(e.target.value)}
            autoComplete="current-password"
            autoFocus
          />
        </Field>
        <Field label={t("newPassword")} hint={t("minChars")}>
          <input
            className="field"
            type="password"
            value={next}
            onChange={(e) => setNext(e.target.value)}
            autoComplete="new-password"
          />
        </Field>
        <Field label={t("confirmPassword")}>
          <input
            className="field"
            type="password"
            value={confirm}
            onChange={(e) => setConfirm(e.target.value)}
            autoComplete="new-password"
          />
        </Field>
        <button
          type="submit"
          className="btn btn-lg btn-primary mt-2 w-full"
          disabled={busy || !current || !validConsolePassword(next) || !confirm}
        >
          {busy ? t("saving") : t("setPasswordContinue")}
        </button>
      </form>
      <p className="mt-4 text-center">
        <button type="button" className="btn btn-ghost" onClick={onLogout}>
          {t("signOut")}
        </button>
      </p>
    </AuthShell>
  );
}
