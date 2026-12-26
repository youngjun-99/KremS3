import { useCallback, useEffect, useState } from "react";
import { api, errorText, type Role, type User } from "../api";
import { useLang } from "../i18n";
import { validConsolePassword } from "../password";
import { Confirm, EmptyState, ErrorLine, Field, Loading, Modal, PageHeader, When } from "../ui";

function RoleSelect({ value, onChange, disabled, title }: { value: Role; onChange: (r: Role) => void; disabled?: boolean; title?: string }) {
  const { t } = useLang();
  return (
    <select
      className="field"
      value={value}
      disabled={disabled}
      title={title}
      onChange={(e) => onChange(e.target.value as Role)}
    >
      <option value="viewer">
        {t("roleViewer")} ({t("roleViewerDesc")})
      </option>
      <option value="admin">
        {t("roleAdmin")} ({t("roleAdminDesc")})
      </option>
    </select>
  );
}

function CreateUserModal({ onClose, onCreated }: { onClose: () => void; onCreated: () => void }) {
  const { t } = useLang();
  const [username, setUsername] = useState("");
  const [displayName, setDisplayName] = useState("");
  const [password, setPassword] = useState("");
  const [role, setRole] = useState<Role>("viewer");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      await api.createUser({ username: username.trim(), display_name: displayName.trim(), role, password });
      onCreated();
      onClose();
    } catch (err) {
      setError(errorText(err, t));
      setBusy(false);
    }
  };

  return (
    <Modal title={t("addUserTitle")} onClose={onClose}>
      <form onSubmit={submit}>
        <ErrorLine error={error} />
        <Field label={t("username")}>
          <input
            className="field font-mono"
            name="new-username"
            value={username}
            autoComplete="off"
            onChange={(e) => setUsername(e.target.value)}
            autoFocus
            autoCapitalize="none"
            spellCheck={false}
          />
        </Field>
        <Field label={t("displayName")}>
          <input className="field" value={displayName} onChange={(e) => setDisplayName(e.target.value)} />
        </Field>
        <Field label={t("password")} hint={t("initialPasswordHint")}>
          <input
            className="field"
            type="password"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
            autoComplete="new-password"
          />
        </Field>
        <Field label={t("role")}>
          <RoleSelect value={role} onChange={setRole} />
        </Field>
        <button type="submit" className="btn btn-primary mt-2 w-full" disabled={busy || !username.trim() || !validConsolePassword(password)}>
          {busy ? t("creating") : t("createUser")}
        </button>
      </form>
    </Modal>
  );
}

function EditUserModal({ user, isSelf, onClose, onSaved }: { user: User; isSelf: boolean; onClose: () => void; onSaved: () => void }) {
  const { t } = useLang();
  const [displayName, setDisplayName] = useState(user.display_name);
  const [role, setRole] = useState<Role>(user.role);
  const [password, setPassword] = useState("");
  const [mustChange, setMustChange] = useState(user.must_change_password);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const patch: Parameters<typeof api.updateUser>[1] = {};
  if (displayName.trim() !== user.display_name) patch.display_name = displayName.trim();
  if (role !== user.role) patch.role = role;
  if (password) patch.password = password;
  if (mustChange !== user.must_change_password) patch.must_change_password = mustChange;
  const dirty = Object.keys(patch).length > 0;
  const valid = !password || validConsolePassword(password);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      await api.updateUser(user.id, patch);
      onSaved();
      onClose();
    } catch (err) {
      setError(errorText(err, t));
      setBusy(false);
    }
  };

  return (
    <Modal title={`${t("editUserTitle")} · ${user.username}`} onClose={onClose}>
      <form onSubmit={submit}>
        <ErrorLine error={error} />
        <Field label={t("displayName")}>
          <input className="field" value={displayName} onChange={(e) => setDisplayName(e.target.value)} autoFocus />
        </Field>
        <Field label={t("role")} hint={isSelf ? t("ownRoleLocked") : !user.has_password ? t("ssoRoleHint") : undefined}>
          <RoleSelect value={role} onChange={setRole} disabled={isSelf || !user.has_password} />
        </Field>
        <Field label={t("resetPassword")} hint={t("resetPasswordHint")}>
          <input
            className="field"
            type="password"
            value={password}
            onChange={(e) => {
              // a password set by an admin is temporary by default
              if (!password && e.target.value) setMustChange(true);
              setPassword(e.target.value);
            }}
            autoComplete="new-password"
          />
        </Field>
        <label className="mb-5 flex min-h-11 cursor-pointer items-center gap-2.5 text-sm text-ink">
          <input type="checkbox" checked={mustChange} disabled={!user.has_password && !password} onChange={(e) => setMustChange(e.target.checked)} />
          {t("requirePasswordChange")}
        </label>
        <button type="submit" className="btn btn-primary w-full" disabled={busy || !dirty || !valid}>
          {busy ? t("saving") : t("save")}
        </button>
      </form>
    </Modal>
  );
}

export function Users({ me, onSelfChanged }: { me: User; onSelfChanged: () => void }) {
  const { t } = useLang();
  const [users, setUsers] = useState<User[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  const [editing, setEditing] = useState<User | null>(null);

  const load = useCallback(() => {
    api
      .listUsers()
      .then((u) => {
        setUsers(u);
        setError(null);
      })
      .catch((e) => setError(errorText(e, t)));
  }, [t]);
  useEffect(load, [load]);

  const changed = (u: User) => {
    load();
    if (u.id === me.id) onSelfChanged();
  };

  return (
    <div>
      <PageHeader
        title={t("usersTitle")}
        desc={t("usersDesc")}
        actions={
          <button type="button" className="btn btn-primary" onClick={() => setCreating(true)}>
            {t("addUser")}
          </button>
        }
      />

      <ErrorLine error={error} />

      {users === null ? (
        error ? null : <Loading />
      ) : users.length === 0 ? (
        <EmptyState>{t("usersEmpty")}</EmptyState>
      ) : (
        <div className="sheet overflow-x-auto">
          <table className="data-table md:min-w-[820px]">
            <thead>
              <tr>
                <th scope="col">{t("username")}</th>
                <th scope="col" className="hidden sm:table-cell">
                  {t("displayName")}
                </th>
                <th scope="col">{t("role")}</th>
                <th scope="col" className="hidden md:table-cell">
                  {t("created")}
                </th>
                <th scope="col" className="hidden md:table-cell">
                  {t("lastLogin")}
                </th>
                <th scope="col" className="cell-actions text-right">
                  <span className="sr-only">{t("ops")}</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {users.map((u) => {
                const self = u.id === me.id;
                return (
                  <tr key={u.id}>
                    <td className="whitespace-nowrap">
                      <span className="font-mono font-medium text-ink">{u.username}</span>
                      {self && <span className="badge badge-ok ml-2">{t("you")}</span>}
                      {u.sso && <span className="badge ml-2">{t("ssoTab")}</span>}
                      {u.must_change_password && <span className="badge badge-danger ml-2">{t("tempPassword")}</span>}
                    </td>
                    <td className="hidden text-ink-2 sm:table-cell">{u.display_name || <span className="text-quiet">-</span>}</td>
                    <td>
                      <select
                        className="field w-auto! min-w-28"
                        value={u.role}
                        disabled={self || !u.has_password}
                        title={self ? t("ownRoleLocked") : !u.has_password ? t("ssoRoleHint") : undefined}
                        aria-label={t("role")}
                        onChange={async (e) => {
                          try {
                            await api.updateUser(u.id, { role: e.target.value as Role });
                            changed(u);
                          } catch (err) {
                            setError(errorText(err, t));
                          }
                        }}
                      >
                        <option value="viewer">{t("roleViewer")}</option>
                        <option value="admin">{t("roleAdmin")}</option>
                      </select>
                    </td>
                    <td className="hidden whitespace-nowrap text-muted md:table-cell">
                      <When ms={u.created_at} />
                    </td>
                    <td className="hidden whitespace-nowrap text-muted md:table-cell">
                      <When ms={u.last_login_at} />
                    </td>
                    <td className="cell-actions text-right whitespace-nowrap">
                      <span className="inline-flex gap-1.5">
                        <button
                          type="button"
                          className="btn btn-sm"
                          onClick={() => setEditing(u)}
                        >
                          {t("edit")}
                        </button>
                        {!self && (
                          <Confirm
                            small
                            danger
                            action={t("delete")}
                            target={u.username}
                            message={t("deleteUserWarn")}
                            onConfirm={async () => {
                              try {
                                await api.deleteUser(u.id);
                                load();
                              } catch (err) {
                                setError(errorText(err, t));
                              }
                            }}
                          />
                        )}
                      </span>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}

      {creating && <CreateUserModal onClose={() => setCreating(false)} onCreated={load} />}
      {editing && (
        <EditUserModal
          user={editing}
          isSelf={editing.id === me.id}
          onClose={() => setEditing(null)}
          onSaved={() => changed(editing)}
        />
      )}
    </div>
  );
}
