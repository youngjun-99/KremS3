import { useEffect, useState } from "react";
import { api, ApiError, errorText, type User } from "../api";
import { useLang } from "../i18n";
import { ssoResult } from "../sso";
import { ErrorLine, Field } from "../ui";
import { AuthShell } from "./AuthShell";

export function Login({ onLogin }: { onLogin: (u: User) => void }) {
  const { t } = useLang();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  // why a single sign-on attempt came back here, read once from the URL
  const [ssoError, setSsoError] = useState(() => {
    const result = ssoResult(window.location.search);
    return result && !result.ok ? result.message : null;
  });
  // null until the server says which ways in there are, so nothing jumps
  const [sso, setSso] = useState<string | null>(null);
  const [leaving, setLeaving] = useState(false);

  useEffect(() => {
    api
      .authMethods()
      .then((r) => setSso(r.sso))
      .catch(() => setSso(""));
    // a reload should not repeat an old result
    if (new URLSearchParams(window.location.search).has("sso")) window.history.replaceState(null, "", window.location.pathname);
    // the browser's Back button restores this page as it was left
    const restore = () => setLeaving(false);
    window.addEventListener("pageshow", restore);
    return () => window.removeEventListener("pageshow", restore);
  }, []);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    setSsoError(null);
    try {
      onLogin(await api.login(username, password));
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  };

  const message =
    error instanceof ApiError && error.code === "unauthorized"
      ? t("badCredentials")
      : error instanceof ApiError && error.code === "slow_down"
        ? t("tooManyAttempts")
        : error
          ? errorText(error, t)
          : ssoError
            ? t(ssoError)
            : null;

  return (
    <AuthShell>
      {sso !== null && (
        <form onSubmit={submit} aria-labelledby="login-title">
          <h1 id="login-title" className="page-title mb-6">
            {t("consoleAccess")}
          </h1>
          <ErrorLine error={message} />
          {sso && (
            <>
              <button
                type="button"
                className="btn btn-lg btn-primary w-full"
                disabled={leaving}
                onClick={() => {
                  setLeaving(true);
                  window.location.assign("/api/auth/sso/login");
                }}
              >
                {t("ssoSignIn", { name: sso })}
              </button>
              <p className="auth-or">{t("ssoOr")}</p>
            </>
          )}
          <Field label={t("username")}>
            <input
              className="field"
              name="username"
              value={username}
              onChange={(e) => setUsername(e.target.value)}
              autoComplete="username"
              autoCapitalize="none"
              autoFocus={!sso}
              spellCheck={false}
            />
          </Field>
          <Field label={t("password")}>
            <input
              className="field"
              name="password"
              type="password"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              autoComplete="current-password"
            />
          </Field>
          <button type="submit" className={`btn btn-lg mt-2 w-full ${sso ? "" : "btn-primary"}`} disabled={busy || !username || !password}>
            {busy ? t("authenticating") : t("signIn")}
          </button>
        </form>
      )}
    </AuthShell>
  );
}
