import { useState } from "react";
import { api, errorText, type BackendSettings, type PoolSettings, type Provider, type RedirectMode, type Tier } from "../api";
import { useLang } from "../i18n";
import { ConfirmDialog, ErrorLine, Field, Modal, Segmented } from "../ui";

const GiB = 1024 ** 3;

const R2_CLASS_A = ["PutObject", "CopyObject", "ListObjectsV2", "CreateMultipartUpload", "UploadPart", "CompleteMultipartUpload", "ListParts"];
const R2_CLASS_B = ["GetObject", "HeadObject"];

/** What a new backend of each kind starts with: a little under the free tier. */
function preset(provider: Provider): Pick<BackendSettings, "tier" | "region" | "quota_bytes" | "unmetered" | "request_pools"> {
  switch (provider) {
    case "r2":
      return {
        tier: "hot",
        region: "auto",
        quota_bytes: 9.5 * GiB,
        unmetered: ["DeleteObject", "AbortMultipartUpload"],
        request_pools: [
          { name: "class_a", ops: R2_CLASS_A, limit: 900_000 },
          { name: "class_b", ops: R2_CLASS_B, limit: 9_000_000 },
        ],
      };
    case "oci":
      return {
        tier: "cold",
        region: "ap-chuncheon-1",
        quota_bytes: 9.5 * GiB,
        unmetered: [],
        request_pools: [{ name: "all", ops: ["*"], limit: 45_000 }],
      };
    default:
      return { tier: "cold", region: "us-east-1", quota_bytes: 10 * GiB, unmetered: [], request_pools: [{ name: "all", ops: ["*"], limit: 0 }] };
  }
}

const R2_ENDPOINT = /^https:\/\/([^./]+)\.r2\.cloudflarestorage\.com\/?$/;
const OCI_ENDPOINT = /^https:\/\/([^./]+)\.compat\.objectstorage\.([^./]+)\.oci\.customer-oci\.com\/?$/;

export function r2Endpoint(account: string): string {
  return `https://${account.trim()}.r2.cloudflarestorage.com`;
}

export function ociEndpoint(namespace: string, region: string): string {
  return `https://${namespace.trim()}.compat.objectstorage.${region.trim()}.oci.customer-oci.com`;
}

/** The account or namespace an R2 or OCI endpoint was built from ("" when it was typed by hand). */
function endpointPart(provider: Provider, endpoint: string): string {
  const m = provider === "r2" ? R2_ENDPOINT.exec(endpoint) : provider === "oci" ? OCI_ENDPOINT.exec(endpoint) : null;
  return m ? m[1] : "";
}

function poolOps(p: PoolSettings): string {
  return p.ops.includes("*") ? "*" : p.ops.join(", ");
}

/** Add (initial undefined) or edit a backend the console manages. */
export function BackendModal({
  initial,
  onClose,
  onSaved,
}: {
  initial?: BackendSettings;
  onClose: () => void;
  onSaved: () => void;
}) {
  const { t } = useLang();
  const editing = !!initial;
  const [provider, setProvider] = useState<Provider>(initial?.provider ?? "oci");
  const [name, setName] = useState(initial?.name ?? "");
  const initialPart = initial ? endpointPart(initial.provider, initial.endpoint) : "";
  const [part, setPart] = useState(initialPart);
  // an endpoint written by hand (krems3.yaml, another region format) stays editable as is
  const [endpoint, setEndpoint] = useState(initial?.endpoint ?? "");
  const derived = provider !== "s3" && (!editing || initialPart !== "");
  const [region, setRegion] = useState(initial?.region ?? preset("oci").region);
  const [bucket, setBucket] = useState(initial?.bucket ?? "");
  const [accessKey, setAccessKey] = useState(initial?.access_key_id ?? "");
  const [secret, setSecret] = useState("");
  const [tier, setTier] = useState<Tier>(initial?.tier ?? preset("oci").tier);
  const [quotaGiB, setQuotaGiB] = useState(String(+((initial?.quota_bytes ?? preset("oci").quota_bytes) / GiB).toFixed(2)));
  const [pools, setPools] = useState<PoolSettings[]>(initial?.request_pools ?? preset("oci").request_pools);
  const [unmetered, setUnmetered] = useState<string[]>(initial?.unmetered ?? preset("oci").unmetered);
  const [resetDay, setResetDay] = useState(String(initial?.period.reset_day ?? 1));
  const [timezone, setTimezone] = useState(initial?.period.timezone ?? "UTC");
  const [redirect, setRedirect] = useState<RedirectMode>(initial?.redirect.mode ?? "");
  const [redirectTtl, setRedirectTtl] = useState(String(initial?.redirect.ttl_minutes || 60));
  const [redirectUrl, setRedirectUrl] = useState(initial?.redirect.url ?? "");
  const [check, setCheck] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [confirmDelete, setConfirmDelete] = useState(false);

  const pickProvider = (p: Provider) => {
    setProvider(p);
    const d = preset(p);
    setTier(d.tier);
    setRegion(d.region);
    setQuotaGiB(String(d.quota_bytes / GiB));
    setPools(d.request_pools);
    setUnmetered(d.unmetered);
    setPart("");
    setEndpoint("");
  };

  const finalEndpoint = !derived ? endpoint.trim() : provider === "r2" ? r2Endpoint(part) : ociEndpoint(part, region);
  const quota = Math.round(parseFloat(quotaGiB) * GiB);
  const ready =
    !!name.trim() &&
    (derived ? !!part.trim() : !!endpoint.trim()) &&
    !!bucket.trim() &&
    !!accessKey.trim() &&
    (editing || !!secret) &&
    quota > 0 &&
    (redirect !== "public" || !!redirectUrl.trim());

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    const body: BackendSettings & { skip_check?: boolean } = {
      name: name.trim(),
      provider,
      tier,
      endpoint: finalEndpoint,
      region: region.trim(),
      bucket: bucket.trim(),
      access_key_id: accessKey.trim(),
      quota_bytes: quota,
      unmetered,
      request_pools: pools,
      period: { reset_day: Number(resetDay) || 1, timezone: timezone.trim() || "UTC" },
      redirect: {
        mode: redirect,
        ttl_minutes: redirect === "presign" ? Number(redirectTtl) || 60 : 0,
        url: redirect === "public" ? redirectUrl.trim() : "",
      },
      skip_check: !check,
    };
    if (secret) body.secret_access_key = secret;
    try {
      if (editing) await api.updateBackend(initial.name, body);
      else await api.createBackend(body);
      onSaved();
      onClose();
    } catch (err) {
      setError(errorText(err, t));
      setBusy(false);
    }
  };

  const remove = async () => {
    setConfirmDelete(false);
    setBusy(true);
    setError(null);
    try {
      await api.deleteBackend(initial!.name);
      onSaved();
      onClose();
    } catch (err) {
      setError(errorText(err, t));
      setBusy(false);
    }
  };

  return (
    <Modal title={editing ? t("backendTitleEdit", { name: initial.name }) : t("backendTitleNew")} onClose={onClose} wide>
      <form onSubmit={submit}>
        <ErrorLine error={error} />

        {!editing && (
          <div className="mb-5">
            <p className="label mb-2">{t("provider")}</p>
            <Segmented<Provider>
              value={provider}
              options={[
                { id: "oci", label: t("providerOCI") },
                { id: "r2", label: t("providerR2") },
                { id: "s3", label: t("providerS3") },
              ]}
              onChange={pickProvider}
            />
          </div>
        )}

        <div className="grid grid-cols-1 gap-x-4 sm:grid-cols-2">
          <Field label={t("backendName")} hint={editing ? undefined : t("backendNameHint")}>
            <input
              className="field font-mono"
              name="backend-name"
              value={name}
              onChange={(e) => setName(e.target.value.toLowerCase())}
              disabled={editing}
              autoComplete="off"
              spellCheck={false}
              placeholder={provider === "r2" ? "r2…" : provider === "oci" ? "oci-a…" : "s3…"}
              autoFocus={!editing}
            />
          </Field>
          <Field label={t("bucket")}>
            <input
              className="field font-mono"
              name="backend-bucket"
              value={bucket}
              onChange={(e) => setBucket(e.target.value)}
              autoComplete="off"
              spellCheck={false}
            />
          </Field>

          {derived && provider === "r2" && (
            <Field label={t("r2Account")} hint={finalEndpoint}>
              <input
                className="field font-mono"
                name="r2-account"
                value={part}
                onChange={(e) => setPart(e.target.value)}
                autoComplete="off"
                spellCheck={false}
              />
            </Field>
          )}
          {derived && provider === "oci" && (
            <>
              <Field label={t("ociNamespace")} hint={finalEndpoint}>
                <input
                  className="field font-mono"
                  name="oci-namespace"
                  value={part}
                  onChange={(e) => setPart(e.target.value)}
                  autoComplete="off"
                  spellCheck={false}
                />
              </Field>
              <Field label={t("region")}>
                <input
                  className="field font-mono"
                  name="oci-region"
                  value={region}
                  onChange={(e) => setRegion(e.target.value)}
                  autoComplete="off"
                  spellCheck={false}
                />
              </Field>
            </>
          )}
          {!derived && (
            <>
              <Field label={t("endpoint")}>
                <input
                  className="field font-mono"
                  name="backend-endpoint"
                  type="url"
                  inputMode="url"
                  value={endpoint}
                  onChange={(e) => setEndpoint(e.target.value)}
                  autoComplete="off"
                  spellCheck={false}
                  placeholder="https://…"
                />
              </Field>
              <Field label={t("region")}>
                <input
                  className="field font-mono"
                  name="backend-region"
                  value={region}
                  onChange={(e) => setRegion(e.target.value)}
                  autoComplete="off"
                  spellCheck={false}
                />
              </Field>
            </>
          )}

          <Field label={t("accessKeyId")}>
            <input
              className="field font-mono"
              name="access-key-id"
              value={accessKey}
              onChange={(e) => setAccessKey(e.target.value)}
              autoComplete="off"
              spellCheck={false}
            />
          </Field>
          <Field label={t("secretAccessKey")} hint={editing ? t("secretKeepHint") : undefined}>
            <input
              className="field font-mono"
              name="secret-access-key"
              type="password"
              value={secret}
              onChange={(e) => setSecret(e.target.value)}
              autoComplete="new-password"
              spellCheck={false}
            />
          </Field>
        </div>

        <div className="mb-5">
          <p className="label mb-2">{t("tierLabel")}</p>
          <Segmented<Tier>
            value={tier}
            options={[
              { id: "hot", label: t("tierHot") },
              { id: "cold", label: t("tierCold") },
            ]}
            onChange={setTier}
          />
          <p className="mt-1.5 max-w-[64ch] text-xs text-muted">{t("tierHelp")}</p>
        </div>

        <div className="grid grid-cols-1 gap-x-4 sm:grid-cols-3">
          <Field label={t("quotaGiB")} hint={t("quotaHint")}>
            <input
              className="field tabular-nums"
              name="quota-gib"
              type="number"
              inputMode="decimal"
              min="0.01"
              step="any"
              value={quotaGiB}
              onChange={(e) => setQuotaGiB(e.target.value)}
            />
          </Field>
          <Field label={t("resetDay")}>
            <input
              className="field tabular-nums"
              name="reset-day"
              type="number"
              inputMode="numeric"
              min="1"
              max="28"
              value={resetDay}
              onChange={(e) => setResetDay(e.target.value)}
            />
          </Field>
          <Field label={t("timezone")}>
            <input
              className="field font-mono"
              name="timezone"
              value={timezone}
              onChange={(e) => setTimezone(e.target.value)}
              autoComplete="off"
              spellCheck={false}
            />
          </Field>
        </div>

        {pools.length > 0 && (
          <fieldset className="mb-5">
            <legend className="label mb-2">
              {t("poolsLabel")} <span className="font-normal">({t("poolLimitHint")})</span>
            </legend>
            <div className="divide-y divide-rule border-y border-rule">
              {pools.map((p, i) => (
                <label key={p.name} className="grid grid-cols-[minmax(0,1fr)_9rem] items-center gap-3 py-2">
                  <span className="min-w-0">
                    <span className="block font-mono text-sm text-ink">{p.name}</span>
                    <span className="block truncate font-mono text-2xs text-muted" title={poolOps(p)}>
                      {poolOps(p)}
                    </span>
                  </span>
                  <input
                    className="field text-right tabular-nums"
                    type="number"
                    inputMode="numeric"
                    min="0"
                    step="1"
                    aria-label={`${p.name} ${t("poolsLabel")}`}
                    value={p.limit}
                    onChange={(e) => {
                      const limit = Math.max(0, Math.floor(Number(e.target.value) || 0));
                      setPools((prev) => prev.map((q, j) => (j === i ? { ...q, limit } : q)));
                    }}
                  />
                </label>
              ))}
            </div>
          </fieldset>
        )}

        <div className="mb-5">
          <p className="label mb-2">{t("redirectLabel")}</p>
          <Segmented<RedirectMode>
            value={redirect}
            options={[
              { id: "", label: t("redirectOff") },
              { id: "presign", label: t("redirectPresign") },
              { id: "public", label: t("redirectPublic") },
            ]}
            onChange={setRedirect}
          />
          <p className="mt-1.5 max-w-[64ch] text-xs text-muted">{t("redirectHelp")}</p>
        </div>
        {redirect === "presign" && (
          <Field label={t("redirectTtl")} hint={t("redirectTtlHint")}>
            <input
              className="field tabular-nums"
              name="redirect-ttl"
              type="number"
              inputMode="numeric"
              min="1"
              max="5040"
              step="1"
              value={redirectTtl}
              onChange={(e) => setRedirectTtl(e.target.value)}
            />
          </Field>
        )}
        {redirect === "public" && (
          <Field label={t("redirectUrl")} hint={t("redirectUrlHint")}>
            <input
              className="field font-mono"
              name="redirect-url"
              type="url"
              inputMode="url"
              value={redirectUrl}
              onChange={(e) => setRedirectUrl(e.target.value)}
              autoComplete="off"
              spellCheck={false}
              placeholder="https://img.example.com…"
            />
          </Field>
        )}

        <label className="mb-5 flex min-h-11 cursor-pointer items-center gap-2.5 text-sm text-ink">
          <input type="checkbox" checked={check} onChange={(e) => setCheck(e.target.checked)} />
          {t("checkFirst")}
        </label>

        <div className="flex flex-wrap items-center justify-between gap-2 border-t border-rule pt-4">
          {editing ? (
            <button type="button" className="btn btn-danger" disabled={busy} onClick={() => setConfirmDelete(true)}>
              {t("deleteBackend")}
            </button>
          ) : (
            <span />
          )}
          <button type="submit" className="btn btn-primary" disabled={busy || !ready}>
            {busy ? t("saving") : editing ? t("save") : t("addBackend")}
          </button>
        </div>
      </form>

      {confirmDelete && initial && (
        <ConfirmDialog
          title={t("deleteBackend")}
          target={initial.name}
          message={t("deleteBackendWarn")}
          confirmLabel={t("delete")}
          danger
          onCancel={() => setConfirmDelete(false)}
          onConfirm={() => void remove()}
        />
      )}
    </Modal>
  );
}
