import type { ReactNode } from "react";
import { Wordmark } from "../icons";
import { LangToggle, useLang } from "../i18n";
import { Rack } from "../Rack";
import { ThemeToggle } from "../theme";

/** Frame shared by the sign-in and forced password-change screens. */
export function AuthShell({ children }: { children: ReactNode }) {
  const { t } = useLang();
  return (
    <div className="grid min-h-dvh lg:grid-cols-[minmax(400px,480px)_minmax(0,1fr)]">
      <div className="flex min-h-dvh flex-col px-6 py-6 sm:px-12">
        <div className="flex items-center justify-between gap-3">
          <Wordmark />
          <span className="flex items-center gap-1">
            <ThemeToggle />
            <LangToggle />
          </span>
        </div>
        <main className="mx-auto flex w-full max-w-[384px] grow flex-col justify-center py-10">{children}</main>
      </div>
      <aside className="auth-field hidden flex-col justify-center gap-12 px-12 py-10 lg:flex xl:px-16">
        <Rack />
        <div className="mx-auto w-full max-w-[880px]">
          <p className="text-[1.75rem] leading-snug font-semibold text-balance">{t("loginLead")}</p>
          <p className="auth-field-muted mt-2 max-w-[60ch] text-base">{t("loginLeadDesc")}</p>
        </div>
      </aside>
    </div>
  );
}
