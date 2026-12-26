// Shared UI primitives: dialogs, notes, tables' furniture and data display.
import { type ReactNode, type RefObject, useEffect, useId, useRef, useState, useSyncExternalStore } from "react";
import { createPortal } from "react-dom";
import type { Tier } from "./api";
import { formatAbsolute, formatBytes, formatCount, formatRelative, type Level } from "./format";
import { Icon } from "./icons";
import { useLang } from "./i18n";

const FOCUSABLE =
  'a[href], button:not([disabled]), input:not([disabled]):not([type="hidden"]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])';

/** Open dialogs, innermost last: only the top one keeps Tab. */
const dialogStack: object[] = [];

/**
 * Moves focus into a dialog when it opens (unless an autoFocus field already
 * took it), keeps Tab and Shift+Tab inside it while it is the top dialog, and
 * hands focus back to whatever opened it on close.
 */
export function useDialogFocus(ref: RefObject<HTMLElement | null>, first?: RefObject<HTMLElement | null>) {
  // read the opener while rendering: an autoFocus field takes focus at commit,
  // before any effect runs
  const [opener] = useState(() => document.activeElement as HTMLElement | null);
  useEffect(() => {
    const id = {};
    dialogStack.push(id);
    const timer = window.setTimeout(() => {
      const el = ref.current;
      if (!el || el.contains(document.activeElement)) return;
      (first?.current ?? el.querySelector<HTMLElement>(FOCUSABLE))?.focus();
    }, 0);
    const onKey = (e: KeyboardEvent) => {
      const el = ref.current;
      if (e.key !== "Tab" || !el || dialogStack[dialogStack.length - 1] !== id) return;
      const items = Array.from(el.querySelectorAll<HTMLElement>(FOCUSABLE)).filter((n) => n.getClientRects().length > 0);
      if (items.length === 0) return;
      const head = items[0];
      const tail = items[items.length - 1];
      const inside = el.contains(document.activeElement);
      if (e.shiftKey && (!inside || document.activeElement === head)) {
        e.preventDefault();
        tail.focus();
      } else if (!e.shiftKey && (!inside || document.activeElement === tail)) {
        e.preventDefault();
        head.focus();
      }
    };
    document.addEventListener("keydown", onKey);
    return () => {
      window.clearTimeout(timer);
      document.removeEventListener("keydown", onKey);
      dialogStack.splice(dialogStack.indexOf(id), 1);
      opener?.focus?.();
    };
  }, [ref, first, opener]);
}

export function Modal({
  title,
  onClose,
  children,
  wide,
}: {
  title: string;
  onClose?: () => void;
  children: ReactNode;
  wide?: boolean;
}) {
  const { t } = useLang();
  const titleId = useId();
  const panelRef = useRef<HTMLDivElement>(null);
  const bodyRef = useRef<HTMLDivElement>(null);
  const firstRef = useRef<HTMLElement | null>(null);
  const closeRef = useRef(onClose);
  closeRef.current = onClose;
  // first focus goes to the body's first control, not the close key in the band
  useEffect(() => {
    firstRef.current = bodyRef.current?.querySelector<HTMLElement>(FOCUSABLE) ?? null;
  });
  useDialogFocus(panelRef, firstRef);
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") closeRef.current?.();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  return createPortal(
    <div
      className="scrim z-[400] flex items-start justify-center overflow-y-auto overscroll-contain p-4 pt-[8dvh]"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) onClose?.();
      }}
    >
      <div
        ref={panelRef}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        className={`entry dialog mb-4 w-full ${wide ? "max-w-2xl" : "max-w-md"}`}
      >
        <div className="entry-band">
          <h2 id={titleId} className="min-w-0 truncate text-sm font-medium">
            {title}
          </h2>
          {onClose && (
            <button type="button" className="btn btn-ghost btn-icon" onClick={onClose} aria-label={t("close")}>
              <Icon name="close" />
            </button>
          )}
        </div>
        <div ref={bodyRef} className="p-5">
          {children}
        </div>
      </div>
    </div>,
    document.body,
  );
}

/**
 * Overlays render into <body> so no transformed ancestor becomes the
 * containing block for their position:fixed layers.
 */
export function Overlay({ children }: { children: ReactNode }) {
  return createPortal(children, document.body);
}

// copyText works in non-secure contexts too: navigator.clipboard only exists
// on HTTPS/localhost, but the console is typically served over plain HTTP on a
// LAN/VPN — fall back to a hidden textarea + execCommand there.
async function copyText(text: string): Promise<boolean> {
  if (window.isSecureContext && navigator.clipboard) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // fall through to the legacy path
    }
  }
  const ta = document.createElement("textarea");
  ta.value = text;
  ta.setAttribute("readonly", "");
  ta.style.position = "fixed";
  ta.style.top = "0";
  ta.style.opacity = "0";
  document.body.appendChild(ta);
  ta.focus();
  ta.select();
  ta.setSelectionRange(0, text.length);
  try {
    return document.execCommand("copy");
  } catch {
    return false;
  } finally {
    ta.remove();
  }
}

export function CopyButton({ text, label, small }: { text: string; label?: string; small?: boolean }) {
  const { t } = useLang();
  const [state, setState] = useState<"idle" | "copied" | "failed">("idle");
  return (
    <button
      type="button"
      className={`btn ${small ? "btn-sm" : ""} ${state === "copied" ? "text-ok!" : ""} ${state === "failed" ? "text-danger!" : ""}`}
      onClick={async () => {
        const ok = await copyText(text);
        setState(ok ? "copied" : "failed");
        setTimeout(() => setState("idle"), 1400);
      }}
    >
      {state === "copied" && <Icon name="check" />}
      <span aria-live="polite">
        {state === "copied" ? t("copied") : state === "failed" ? t("copyFailed") : (label ?? t("copy"))}
      </span>
    </button>
  );
}

export function Field({ label, children, hint }: { label: string; children: ReactNode; hint?: string }) {
  return (
    <label className="mb-4 block">
      <span className="label mb-1.5 block">{label}</span>
      {children}
      {hint && <span className="mt-1.5 block text-xs text-muted">{hint}</span>}
    </label>
  );
}

export function ErrorLine({ error }: { error: ReactNode }) {
  if (!error) return null;
  return (
    <p role="alert" className="mb-4 flex gap-2 rounded-md bg-danger-soft px-3 py-2.5 text-sm text-danger">
      <Icon name="warning" className="mt-0.5 h-4 w-4 shrink-0" />
      <span className="min-w-0">{error}</span>
    </p>
  );
}

export function SuccessLine({ message }: { message: ReactNode }) {
  if (!message) return null;
  return (
    <p role="status" className="mb-4 flex gap-2 rounded-md bg-ok-soft px-3 py-2.5 text-sm text-ok">
      <Icon name="checkCircle" className="mt-0.5 h-4 w-4 shrink-0" />
      <span className="min-w-0">{message}</span>
    </p>
  );
}

export function Note({ children }: { children: ReactNode }) {
  return (
    <p className="well mb-4 flex gap-2 px-3 py-2.5 text-sm text-ink-2">
      <Icon name="info" className="mt-0.5 h-4 w-4 shrink-0 text-muted" />
      <span className="min-w-0">{children}</span>
    </p>
  );
}

export function EmptyState({ children }: { children: ReactNode }) {
  return (
    <div className="sheet px-6 py-14 text-center">
      <p className="mx-auto max-w-[46ch] text-sm text-muted">{children}</p>
    </div>
  );
}

/** Ruled skeleton lines while a list loads; the words are for screen readers. */
export function Loading() {
  const { t } = useLang();
  return (
    <div className="space-y-4 px-5 py-6" role="status">
      <span className="sr-only">{t("loading")}</span>
      {[72, 88, 56].map((w) => (
        <span key={w} className="skeleton" style={{ width: `${w}%` }} aria-hidden />
      ))}
    </div>
  );
}

export function PageHeader({ title, desc, actions }: { title: string; desc?: string; actions?: ReactNode }) {
  return (
    <div className="mb-6 flex flex-wrap items-end justify-between gap-x-6 gap-y-3">
      <div className="min-w-0">
        <h1 className="page-title">{title}</h1>
        {desc && <p className="mt-1.5 max-w-[72ch] text-sm text-muted">{desc}</p>}
      </div>
      {actions && <div className="flex flex-wrap items-center gap-2">{actions}</div>}
    </div>
  );
}

export function RefreshButton({ onClick, busy }: { onClick: () => void; busy?: boolean }) {
  const { t } = useLang();
  return (
    <button type="button" className="btn" onClick={onClick} disabled={busy}>
      <Icon name="refresh" className={`h-4 w-4 ${busy ? "spin keep-motion" : ""}`} />
      {t("refresh")}
    </button>
  );
}

/** Centered confirm dialog for destructive actions (controlled). */
export function ConfirmDialog({
  title,
  message,
  target,
  confirmLabel,
  danger,
  onConfirm,
  onCancel,
}: {
  title: string;
  message: ReactNode;
  /** what is being acted on (key, id, …) — shown prominently */
  target?: string;
  confirmLabel?: string;
  danger?: boolean;
  onConfirm: () => void;
  onCancel: () => void;
}) {
  const { t } = useLang();
  const titleId = useId();
  const panelRef = useRef<HTMLDivElement>(null);
  const confirmRef = useRef<HTMLButtonElement>(null);
  const cancelRef = useRef(onCancel);
  cancelRef.current = onCancel;
  useDialogFocus(panelRef, confirmRef);
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") cancelRef.current();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  return createPortal(
    <div
      className="scrim z-[450] flex items-center justify-center overscroll-contain p-4"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) onCancel();
      }}
    >
      <div
        ref={panelRef}
        className="entry dialog w-full max-w-sm"
        role="alertdialog"
        aria-modal="true"
        aria-labelledby={titleId}
      >
        <div className="p-5">
          <h2 id={titleId} className="flex items-center gap-2 text-base font-medium text-ink">
            <Icon name="warning" className={`h-5 w-5 shrink-0 ${danger ? "text-danger" : "text-muted"}`} />
            {title}
          </h2>
          {target && (
            <p className="well mt-3 truncate px-2.5 py-1.5 font-mono text-xs text-ink" title={target}>
              {target}
            </p>
          )}
          <div className="mt-3 text-sm text-muted">{message}</div>
        </div>
        <div className="flex justify-end gap-2 border-t border-rule px-5 py-3">
          <button type="button" className="btn" onClick={onCancel}>
            {t("cancel")}
          </button>
          <button
            ref={confirmRef}
            type="button"
            className={`btn ${danger ? "btn-danger-solid" : "btn-primary"}`}
            onClick={onConfirm}
          >
            {confirmLabel ?? title}
          </button>
        </div>
      </div>
    </div>,
    document.body,
  );
}

/** Button that opens a ConfirmDialog. */
export function Confirm({
  message,
  action,
  title,
  target,
  onConfirm,
  danger,
  small,
  disabled,
}: {
  message: ReactNode;
  action: string;
  title?: string;
  target?: string;
  onConfirm: () => void | Promise<void>;
  danger?: boolean;
  small?: boolean;
  disabled?: boolean;
}) {
  const [open, setOpen] = useState(false);
  return (
    <>
      <button
        type="button"
        className={`btn ${small ? "btn-sm" : ""} ${danger ? (small ? "btn-danger-quiet" : "btn-danger") : ""}`}
        onClick={() => setOpen(true)}
        disabled={disabled}
      >
        {action}
      </button>
      {open && (
        <ConfirmDialog
          title={title ?? action}
          confirmLabel={action}
          message={message}
          target={target}
          danger={danger}
          onCancel={() => setOpen(false)}
          onConfirm={() => {
            setOpen(false);
            void onConfirm();
          }}
        />
      )}
    </>
  );
}

/** Segmented choice: one of a few, all visible. */
export function Segmented<T extends string>({
  value,
  options,
  onChange,
}: {
  value: T;
  options: { id: T; label: string }[];
  onChange: (v: T) => void;
}) {
  return (
    <div className="segmented flex-wrap">
      {options.map((o) => (
        <button key={o.id} type="button" aria-pressed={value === o.id} onClick={() => onChange(o.id)}>
          {o.label}
        </button>
      ))}
    </div>
  );
}

// ── data display ──────────────────────────────────────────────────────

/** One shared 30 s clock so hundreds of relative timestamps re-render together. */
const clock = (() => {
  let now = Date.now();
  const listeners = new Set<() => void>();
  let timer: number | undefined;
  return {
    subscribe(fn: () => void) {
      listeners.add(fn);
      if (timer === undefined) {
        timer = window.setInterval(() => {
          now = Date.now();
          listeners.forEach((l) => l());
        }, 30_000);
      }
      return () => {
        listeners.delete(fn);
        if (listeners.size === 0 && timer !== undefined) {
          window.clearInterval(timer);
          timer = undefined;
        }
      };
    },
    get: () => now,
  };
})();

export function useNow(): number {
  return useSyncExternalStore(clock.subscribe, clock.get);
}

/** Relative time with the absolute local time as tooltip; 0 = never. */
export function When({ ms, className }: { ms: number; className?: string }) {
  const { lang, t } = useLang();
  // the shared clock only triggers re-renders; read the wall clock so rows
  // rendered right after a reload don't compare against a 30 s old "now"
  const now = Math.max(useNow(), Date.now());
  if (!ms) {
    return <span className={`text-quiet ${className ?? ""}`}>{t("never")}</span>;
  }
  return (
    <time className={className} dateTime={new Date(ms).toISOString()} title={formatAbsolute(ms)}>
      {formatRelative(ms, now, lang)}
    </time>
  );
}

/** IEC size with the exact byte count as tooltip. */
export function Bytes({ n, className }: { n: number; className?: string }) {
  const { lang, t } = useLang();
  return (
    <span className={`whitespace-nowrap tabular-nums ${className ?? ""}`} title={t("bytesExact", { n: formatCount(n, lang) })}>
      {formatBytes(n)}
    </span>
  );
}

/** A tier is named by its shelf from the mark, then the word; nothing when untiered. */
export function TierBadge({ tier }: { tier: Tier | "" }) {
  const { t } = useLang();
  if (!tier) return null;
  return <span className={`tier ${tier === "hot" ? "tier-hot" : "tier-cold"}`}>{tier === "hot" ? t("tierHot") : t("tierCold")}</span>;
}

/** Usage bar. Segments are ratios of the whole (0–1); they are clamped to 100 %. */
export function Meter({
  segments,
  large,
  label,
  tier,
}: {
  segments: { value: number; level?: Level; soft?: boolean }[];
  large?: boolean;
  label: string;
  /** colours the bar with its shelf */
  tier?: Tier | "";
}) {
  let left = 1;
  const total = segments.reduce((a, s) => a + Math.max(0, s.value), 0);
  const bar = (
    <div
      className={`meter ${large ? "meter-lg" : ""}`}
      data-tier={tier || undefined}
      role="meter"
      aria-label={label}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={Math.round(Math.min(1, total) * 100)}
    >
      {segments.map((s, i) => {
        const w = Math.max(0, Math.min(left, s.value));
        left -= w;
        if (w <= 0) return null;
        return (
          <span
            key={i}
            className={`meter-seg ${s.level && s.level !== "ok" ? s.level : ""} ${s.soft ? "soft" : ""}`}
            style={{ width: `${w * 100}%` }}
          />
        );
      })}
    </div>
  );
  // the large one is a shelf of crates
  return large ? <div className="shelf">{bar}</div> : bar;
}

/** Small label/value pair used by the stat strip and the detail drawer. */
export function Stat({ label, children, hint }: { label: string; children: ReactNode; hint?: string }) {
  return (
    <div className="min-w-0">
      <dt className="label" title={hint}>
        {label}
      </dt>
      <dd className="mt-0.5 truncate text-sm text-ink">{children}</dd>
    </div>
  );
}
