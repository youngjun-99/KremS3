import { useCallback, useEffect, useState } from "react";
import { api, ApiError, errorText, onAuthFailure, type User } from "./api";
import { formatPercent } from "./format";
import { Icon, Logo, Wordmark, type IconName } from "./icons";
import { LangToggle, useLang } from "./i18n";
import { Link, NavProvider, useNav } from "./nav";
import { AccountModal } from "./pages/AccountModal";
import { ForcePasswordChange } from "./pages/ForcePasswordChange";
import { Jobs } from "./pages/Jobs";
import { Login } from "./pages/Login";
import { Objects } from "./pages/Objects";
import { Overview } from "./pages/Overview";
import { Sessions } from "./pages/Sessions";
import { Settings } from "./pages/Settings";
import { Uploads } from "./pages/Uploads";
import { Users } from "./pages/Users";
import { canSeeTab, visibleTabs } from "./permissions";
import { buildPath } from "./route";
import { ssoResult } from "./sso";
import { ThemeToggle } from "./theme";
import { ErrorLine, SuccessLine } from "./ui";
import { totalProgress } from "./upload";
import { isActive, UploadQueueProvider, useUploadQueue } from "./uploadQueue";

export default function App() {
  const { t } = useLang();
  const [user, setUser] = useState<User | null | "loading">("loading");
  const [bootError, setBootError] = useState<unknown>(null);

  const refreshMe = useCallback(() => {
    api
      .me()
      .then((u) => {
        setBootError(null);
        setUser(u);
      })
      .catch((e) => {
        if (e instanceof ApiError && e.status === 401) {
          setBootError(null);
          setUser(null);
        } else {
          setBootError(e);
        }
      });
  }, []);

  useEffect(refreshMe, [refreshMe]);

  // an expired session anywhere → login; a forced password change → its gate
  useEffect(() => {
    onAuthFailure((why) => {
      if (why === "unauthorized") setUser(null);
      else refreshMe();
    });
    return () => onAuthFailure(null);
  }, [refreshMe]);

  if (user === "loading") {
    return (
      <div className="flex min-h-dvh flex-col items-center justify-center gap-4 px-4 text-sm text-muted">
        {bootError ? (
          <>
            <p role="alert" className="flex max-w-md gap-2 text-danger">
              <Icon name="warning" className="mt-0.5 h-4 w-4 shrink-0" />
              <span>
                {t("bootFailed")}: {errorText(bootError, t)}
              </span>
            </p>
            <button type="button" className="btn" onClick={refreshMe}>
              {t("retry")}
            </button>
          </>
        ) : (
          <span className="flex items-center gap-2" role="status">
            <Logo className="h-6 w-6 text-ink" />
            {t("loading")}…
          </span>
        )}
      </div>
    );
  }

  if (user === null) {
    return <Login onLogin={(u) => setUser(u)} />;
  }

  // Bootstrap admin/admin (or any flagged account) must set a new password
  // before anything else is reachable.
  if (user.must_change_password) {
    return (
      <ForcePasswordChange
        user={user}
        onDone={refreshMe}
        onLogout={() => void api.logout().finally(() => setUser(null))}
      />
    );
  }

  return (
    <NavProvider>
      <UploadQueueProvider>
        <Shell user={user} refreshMe={refreshMe} onLoggedOut={() => setUser(null)} />
      </UploadQueueProvider>
    </NavProvider>
  );
}

const TAB_ICONS: Record<string, IconName> = {
  overview: "overview",
  objects: "objects",
  uploads: "uploads",
  jobs: "jobs",
  users: "users",
  sessions: "sessions",
  settings: "settings",
};

function Shell({ user, refreshMe, onLoggedOut }: { user: User; refreshMe: () => void; onLoggedOut: () => void }) {
  const { t } = useLang();
  const { route } = useNav();
  const [healthy, setHealthy] = useState(true);
  const [version, setVersion] = useState("");
  const [accountOpen, setAccountOpen] = useState(false);
  // the result of connecting single sign-on, read once from the URL
  const [sso] = useState(() => ssoResult(window.location.search));
  useEffect(() => {
    if (sso) window.history.replaceState(null, "", window.location.pathname);
  }, [sso]);

  // gateway health dot in the header
  useEffect(() => {
    const check = () =>
      fetch("/healthz", { cache: "no-store" })
        .then((r) => setHealthy(r.ok))
        .catch(() => setHealthy(false));
    check();
    const timer = setInterval(check, 30_000);
    return () => clearInterval(timer);
  }, []);

  // version for the footer
  useEffect(() => {
    api
      .overview()
      .then((o) => setVersion(o.version.replace(/^v/, "")))
      .catch(() => {});
  }, []);

  const tabs = visibleTabs(user.role);
  const tab = canSeeTab(user.role, route.tab) ? route.tab : "overview";
  const label = user.display_name || user.username;

  // on a narrow screen the tab row scrolls: keep the open tab in view
  useEffect(() => {
    document.querySelector(".app-tabs [aria-current=page]")?.scrollIntoView({ block: "nearest", inline: "nearest" });
  }, [tab]);

  return (
    <div className="app">
      <a className="skip-link" href="#main-content">
        {t("skipToMain")}
      </a>
      <header className="app-rail">
        <Link href="/" className="app-brand" aria-label="KremS3">
          <Wordmark />
        </Link>

        <nav aria-label={t("navPrimary")} className="app-tabs">
          {tabs.map(({ id, labelKey }) => (
            <Link key={id} href={buildPath(id)} className="tab-item" aria-current={tab === id ? "page" : undefined}>
              <Icon name={TAB_ICONS[id]} />
              {t(labelKey)}
            </Link>
          ))}
        </nav>

        <div className="app-status">
          <UploadChip />
          <span role="status" className={`status-line ${healthy ? "is-ok" : "is-down"}`}>
            <Icon name={healthy ? "checkCircle" : "warning"} />
            <span className="sr-only sm:not-sr-only">{healthy ? t("gatewayOnline") : t("gatewayUnreachable")}</span>
          </span>
        </div>

        <div className="app-tools">
          <button
            type="button"
            className="app-account btn btn-ghost gap-2 px-2"
            onClick={() => setAccountOpen(true)}
            title={t("accountTitle")}
            aria-haspopup="dialog"
          >
            <Icon name="account" className="h-5 w-5" />
            <span className="sr-only truncate text-ink md:not-sr-only">{label}</span>
          </button>
          <ThemeToggle />
          <LangToggle />
        </div>
      </header>

      <div className="app-body">
      <main id="main-content" className="mx-auto w-full max-w-7xl grow px-4 py-6 sm:px-6 sm:py-8 lg:px-8">
        {sso && (sso.ok ? <SuccessLine message={t(sso.message)} /> : <ErrorLine error={t(sso.message)} />)}
        {tab === "overview" && <Overview role={user.role} />}
        {tab === "objects" && <Objects role={user.role} />}
        {tab === "uploads" && <Uploads role={user.role} />}
        {tab === "jobs" && <Jobs role={user.role} />}
        {tab === "users" && <Users me={user} onSelfChanged={refreshMe} />}
        {tab === "sessions" && <Sessions />}
        {tab === "settings" && <Settings />}
      </main>

      <footer className="border-t border-rule">
        <div className="mx-auto flex max-w-7xl flex-col gap-2 px-4 py-4 text-xs text-muted sm:flex-row sm:items-center sm:justify-between sm:px-6 lg:px-8">
          <p className="flex flex-wrap gap-x-4 gap-y-1">
            <span>
              <span className="font-medium text-ink" translate="no">
                KremS3
              </span>
              {version && <span className="ml-1.5 font-mono tabular-nums">{/^\d/.test(version) ? `v${version}` : version}</span>}
            </span>
            <span>{t("footerTagline")}</span>
          </p>
          <p className="flex items-center gap-4">
            <a className="underline-offset-4 hover:text-ink hover:underline" href="https://github.com/youngjun-99/krems3" target="_blank" rel="noreferrer">
              GitHub
            </a>
            <a className="underline-offset-4 hover:text-ink hover:underline" href="https://hub.docker.com/r/nyj5979/krems3" target="_blank" rel="noreferrer">
              Docker Hub
            </a>
          </p>
        </div>
      </footer>
      </div>

      {accountOpen && (
        <AccountModal
          me={user}
          onClose={() => setAccountOpen(false)}
          onChanged={refreshMe}
          onLogout={() => {
            void api.logout().finally(onLoggedOut);
          }}
        />
      )}
    </div>
  );
}

/** Header line while browser uploads run, visible from every tab. */
function UploadChip() {
  const { t } = useLang();
  const { items } = useUploadQueue();
  const batch = items.filter((i) => i.status !== "rejected" && i.status !== "canceled");
  if (!items.some(isActive)) return null;
  const done = batch.filter((i) => i.status === "done").length;
  return (
    <Link
      href={buildPath("objects")}
      className="status-line hidden text-ink! hover:underline md:inline-flex"
      title={t("uploadQueue")}
    >
      <Icon name="upload" className="h-4 w-4" />
      {t("uploadsActive", { done, total: batch.length })}
      <span className="font-mono tabular-nums">{formatPercent(totalProgress(batch))}</span>
    </Link>
  );
}
