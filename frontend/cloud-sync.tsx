import { DialogContent, WaitingSurface } from "@panasms/ui";
import { useCallback, useEffect, useId, useRef, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import * as Dialog from "@radix-ui/react-dialog";
import {
  mdiCloudSyncOutline,
  mdiGoogleDrive,
  mdiDropbox,
  mdiGithub,
  mdiArrowUp,
  mdiChevronRight,
  mdiChevronDown,
  mdiHomeOutline,
  mdiHarddisk,
  mdiPlus,
  mdiPause,
  mdiPlay,
  mdiSync,
  mdiDeleteOutline,
  mdiClose,
  mdiLinkVariant,
  mdiArrowRight,
  mdiArrowLeft,
  mdiSwapHorizontal,
  mdiFolderOutline,
  mdiAlertCircleOutline,
} from "@mdi/js";
import { Button, Icon, Notice, SectionNav } from "@panasms/ui";
import { registerModule } from "@panasms/runtime";
import { request } from "@panasms/client";
import { useSearchParams } from "react-router-dom";
import {
  registerTranslations,
  registerServerMessages,
  translator,
} from "@panasms/i18n";
import { ProviderConnect } from "@panasms/external";
import messages from "./server-messages.json";
import en from "./locales/en.json";
import ru from "./locales/ru.json";
import uk from "./locales/uk.json";
import "./cloud-sync.css";
import { TaskProgress } from "./task-progress";
import type { SyncProgress } from "./progress";
registerTranslations("cloud-sync", { en, ru, uk });
registerServerMessages("cloud-sync", messages);
const tr = translator("cloud-sync");
type Account = {
  id: string;
  provider: string;
  label: string;
  identity: string;
  error: string;
};
type Task = {
  progress?: SyncProgress;
 branch?: string;
  id: string;
  account: string;
  name: string;
  local: string;
  remote: string;
  direction: string;
  paused: number;
  recovery?: string;
  retry_at?: number;
  status: string;
  error: string;
  last_sync: number;
};
const taskStatus = (task: Task) =>
  task.paused && task.status === "running" ? "pausing" :
  task.recovery === "volume"
    ? "waitingVolume"
    : task.retry_at
      ? "waitingRetry"
      : task.recovery === "history" && !task.paused
        ? "recovering"
        : task.paused
          ? "paused"
          : task.status;
type State = {
  accounts: Account[];
  tasks: Task[];
  history: {
    id: number;
    task: string;
    at: number;
    kind: string;
    message: string;
  }[];
};
type Connection = { id: string; provider: string; email: string; name: string };
const empty: State = { accounts: [], tasks: [], history: [] };
const providerIcon = (id: string) =>
  id === "github" ? mdiGithub : id === "drive" ? mdiGoogleDrive : id === "dropbox" ? mdiDropbox : mdiCloudSyncOutline;
const providerLabel = (id?: string) =>
  id === "github" ? "GitHub" : id === "drive" ? "Google Drive" : id === "dropbox" ? "Dropbox" : tr("title");
async function api<T>(body?: unknown): Promise<T> {
  const result = await request<T & { error?: string }>(
    "module-api/cloud-sync/" + (body ? "action" : "state"),
    body ? "POST" : "GET",
    body,
  );
  if (result.error) throw Error(result.error);
  return result;
}
type Repository = { id: number; full_name: string; private: boolean };
function RepositoryPicker({ account, value, onChange }: { account: string; value: string; onChange: (value: string) => void }) {
  const id = useId();
  const root = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(false);
  const [text, setText] = useState(value);
  const [search, setSearch] = useState("");
  const [debounced, setDebounced] = useState("");
  const [active, setActive] = useState(-1);
  useEffect(() => {
    const timer = setTimeout(() => setDebounced(search.trim()), 400);
    return () => clearTimeout(timer);
  }, [search]);
  useEffect(() => {
    const outside = (event: PointerEvent) => {
      if (!root.current?.contains(event.target as Node)) setOpen(false);
    };
    document.addEventListener("pointerdown", outside);
    return () => document.removeEventListener("pointerdown", outside);
  }, []);
  const query = useQuery({
    queryKey: ["cloud-sync-repositories", account, debounced],
    queryFn: () => api<{ repositories: Repository[]; more?: boolean }>({action: "repositories", account, query: debounced}),
    enabled: open,
    retry: false,
    staleTime: 30000,
  });
  const pending = search.trim() !== debounced || query.isFetching;
  const rows = pending || query.error ? [] : query.data?.repositories ?? [];
  useEffect(() => setActive(-1), [debounced, query.data]);
  useEffect(() => {
    if (open && active >= 0) document.getElementById(`${id}-${active}`)?.scrollIntoView({block:"nearest"});
  }, [active, open, id]);
  const choose = (repo: Repository) => {
    onChange(repo.full_name);setText(repo.full_name);setOpen(false);setActive(-1);
  };
  return <div ref={root} className="cloud-repository-picker" data-repository-open={open} data-dialog-popup onKeyDown={(event) => {
    if (event.key === "Escape" && open) {event.preventDefault();event.stopPropagation();setOpen(false);root.current?.querySelector("input")?.focus();}
  }} onBlur={(event) => {
    if (!event.currentTarget.contains(event.relatedTarget as Node)) setOpen(false);
  }}>
    <label htmlFor={id}>{tr("repository")}</label>
    <div className="cloud-repository-control"><input id={id} role="combobox" aria-autocomplete="list" aria-expanded={open} aria-controls={`${id}-list`}
      aria-activedescendant={open && active >= 0 && rows[active] ? `${id}-${active}` : undefined}
      aria-describedby={`${id}-hint`} autoComplete="off" placeholder={tr("repositorySearch")} maxLength={128}
      value={text} onFocus={() => setOpen(true)} onClick={() => setOpen(true)}
      onChange={(event) => {setText(event.target.value);setSearch(event.target.value);onChange("");setActive(-1);setOpen(true);}}
      onKeyDown={(event) => {
        if (event.nativeEvent.isComposing) return;
        if (event.key === "Escape" && open) {event.preventDefault();event.stopPropagation();setOpen(false);}
        else if (event.key === "ArrowDown" || event.key === "ArrowUp") {
          event.preventDefault();setOpen(true);setActive(index => rows.length ? index < 0 ? (event.key === "ArrowDown" ? 0 : rows.length - 1) : (index + (event.key === "ArrowDown" ? 1 : -1) + rows.length) % rows.length : -1);
        } else if (event.key === "Enter" && open) {
          event.preventDefault();if (rows[active]) choose(rows[active]);
        }
      }} />
    <Button type="button" className="cloud-repository-toggle" aria-label={tr("chooseRepository")} aria-expanded={open}
      onMouseDown={event => event.preventDefault()} onClick={() => {if (!open) root.current?.querySelector("input")?.focus();setOpen(!open);}}><Icon path={mdiChevronDown} /></Button>
    {open && <div className="multi-select-popover cloud-repository-results">
      <div role="status">{pending ? tr("repositoryLoading") : query.error ? query.error.message : !rows.length ? tr(debounced ? "repositoryNoMatches" : "noRepositories") : query.data?.more ? tr("repositoryMore") : ""}</div>
      {query.error && <Button type="button" onClick={() => void query.refetch()}>{tr("retry")}</Button>}
      <div role="listbox" id={`${id}-list`} aria-label={tr("repository")} aria-busy={pending}>
        {rows.map((repo,index) => <div role="option" id={`${id}-${index}`} key={repo.id} aria-selected={repo.full_name === value}
          className="cloud-repository-option" data-active={active === index}
          onMouseDown={event => event.preventDefault()} onMouseEnter={() => setActive(index)} onClick={() => choose(repo)}>
          <span>{repo.full_name}</span>{repo.private && <small>{tr("privateRepository")}</small>}
        </div>)}
      </div>
    </div>}
    </div><p id={`${id}-hint`} className="muted">{tr("repositorySearchHelp")}</p>
  </div>;
}
type FolderNode = {
  name: string;
  path: string;
  kind?: string;
  reason?: string;
};
type FolderListing = {
  folders: FolderNode[];
  roots?: FolderNode[];
  selectable: boolean;
};
function LocalPath({ path }: { path: string }) {
  const roots = useQuery({
    queryKey: ["cloud-local-tree", "roots"],
    queryFn: () => api<FolderListing>({ action: "local.folders", path: "" }),
    staleTime: 30000,
  });
  const root = roots.data?.roots
    ?.filter(
      (r) => !r.reason && (path === r.path || path.startsWith(r.path + "/")),
    )
    .sort((a, b) => b.path.length - a.path.length)[0];
  const label = root?.kind === "home" ? tr("homeFolder") : root?.name;
  const parts = root
    ? [label!, ...path.slice(root.path.length).split("/").filter(Boolean)]
    : [path];
  return (
    <p className="cloud-location-path" title={path}>
      {root && (
        <Icon path={root.kind === "home" ? mdiHomeOutline : mdiHarddisk} />
      )}
      <span>{parts.join(" / ")}</span>
    </p>
  );
}
function LocalFolderBranch({
  node,
  selected,
  onSelect,
}: {
  node: FolderNode;
  selected: string;
  onSelect: (path: string) => void;
}) {
  const [expanded, setExpanded] = useState(false);
  useEffect(() => {
    if (selected === node.path || selected.startsWith(node.path + "/"))
      setExpanded(true);
  }, [selected, node.path]);
  const data = useQuery({
    queryKey: ["cloud-local-tree", node.path],
    queryFn: () =>
      api<FolderListing>({ action: "local.folders", path: node.path }),
    enabled: expanded && !node.reason,
  });
  const title = node.kind === "home" ? tr("homeFolder") : node.name;
  return (
    <li>
      <div className="cloud-tree-row" data-selected={selected === node.path}>
        <Button
          type="button"
          disabled={!!node.reason}
          title={
            tr(expanded ? "collapseFolder" : "expandFolder") + " · " + title
          }
          aria-label={
            tr(expanded ? "collapseFolder" : "expandFolder") + " · " + title
          }
          aria-expanded={expanded}
          onClick={() => setExpanded(!expanded)}
        >
          <Icon path={expanded ? mdiChevronDown : mdiChevronRight} />
        </Button>
        <button
          type="button"
          className="cloud-tree-name"
          disabled={!!node.reason}
          title={node.path}
          aria-current={selected === node.path ? "true" : undefined}
          onClick={() => {
            setExpanded(true);
            onSelect(node.path);
          }}
        >
          <Icon
            path={
              node.kind === "home"
                ? mdiHomeOutline
                : node.kind === "volume"
                  ? mdiHarddisk
                  : mdiFolderOutline
            }
          />
          <span>
            {title}
            {node.kind && <small>{node.path}</small>}
          </span>
        </button>
      </div>
      {node.reason && (
        <p className="cloud-tree-note">{tr("unavailableVolume")}</p>
      )}
      {expanded && !node.reason && (
        <ul>
          {data.isPending ? (
            <li className="cloud-tree-note">{tr("working")}</li>
          ) : data.error ? (
            <li>
              <Notice error>{data.error.message}</Notice>
            </li>
          ) : data.data?.folders.length ? (
            data.data.folders.map((child) => (
              <LocalFolderBranch
                key={child.path}
                node={child}
                selected={selected}
                onSelect={onSelect}
              />
            ))
          ) : (
            <li className="cloud-tree-note">{tr("noFolders")}</li>
          )}
        </ul>
      )}
    </li>
  );
}
function LocalFolderTree({
  selected,
  onSelect,
}: {
  selected: string;
  onSelect: (path: string) => void;
}) {
  const data = useQuery({
    queryKey: ["cloud-local-tree", "roots"],
    queryFn: () => api<FolderListing>({ action: "local.folders", path: "" }),
  });
  return (
    <div className="cloud-local-tree">
      {data.isPending && <p>{tr("working")}</p>}
      {data.error && <Notice error>{data.error.message}</Notice>}
      {["home", "volume"].map((kind) => (
        <section key={kind}>
          <h3>{tr(kind === "home" ? "quickPlaces" : "volumes")}</h3>
          <ul>
            {data.data?.roots
              ?.filter((root) => root.kind === kind)
              .map((root) => (
                <LocalFolderBranch
                  key={root.kind + root.path}
                  node={root}
                  selected={selected}
                  onSelect={onSelect}
                />
              ))}
          </ul>
        </section>
      ))}
    </div>
  );
}
export function CloudSyncPage() {
  const mounted = useRef(false);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);
  const queryClient = useQueryClient();
  const query = useQuery({
    queryKey: ["cloud-sync"],
    queryFn: () => api<State>(),
    refetchInterval: 2000,
  });
  const state = query.data ?? empty;
  const [searchParams, setSearchParams] = useSearchParams();
  const searchParamsRef = useRef(searchParams);
  searchParamsRef.current = searchParams;
  const accountID = searchParams.get("account") ?? "";
  const selectedID = searchParams.get("sync") ?? "";
  const accountSelection = selectedID.startsWith("account:");
  const explicitAccountID = accountSelection ? selectedID.slice(8) : accountID;
  const defaultSelection = !accountID && !selectedID;
  const selectedTask =
    (!accountSelection && state.tasks.find((task) => task.id === selectedID)) ||
    (defaultSelection ? state.tasks[0] : undefined);
  const account =
    state.accounts.find((item) => item.id === (selectedTask?.account ?? explicitAccountID)) ??
    (defaultSelection ? state.accounts[0] : undefined);
  const select = useCallback(
    (account: string, sync = account ? "account:" + account : "", replace = false) => {
      const next = new URLSearchParams(searchParamsRef.current);
      if (account) next.set("account", account);
      else next.delete("account");
      if (sync) next.set("sync", sync);
      else next.delete("sync");
      setSearchParams(next, { replace });
    },
    [setSearchParams],
  );
  useEffect(() => {
    if (!query.isSuccess || !query.isFetchedAfterMount) return;
    if (account) {
      const sync = selectedTask?.id ?? "account:" + account.id;
      if (accountID !== account.id || selectedID !== sync)
        select(account.id, sync, true);
    } else if (!state.accounts.length && (accountID || selectedID)) {
      select("", "", true);
    }
  }, [query.isSuccess, query.isFetchedAfterMount, account?.id, selectedTask?.id, accountID, selectedID, state.accounts.length, select]);
  const [dialog, setDialog] = useState<"account" | "task" | null>(null);
  const [reconnect, setReconnect] = useState<Account | null>(null);
  const [provider, setProvider] = useState<"drive" | "dropbox" | "github">("drive");
  const [label, setLabel] = useState("");
  const [step, setStep] = useState(1);
  const [taskAccount, setTaskAccount] = useState("");
  const [remoteChosen, setRemoteChosen] = useState(false);
  const [picker, setPicker] = useState<"local" | "remote" | null>(null);
  const [browsePath, setBrowsePath] = useState("");
  const [canChoose, setCanChoose] = useState(false);
  const [folderName, setFolderName] = useState("");
  const [newAccount, setNewAccount] = useState(false);
  const [connectionId, setConnectionId] = useState("");
  const [name, setName] = useState("");
  const [local, setLocal] = useState("");
  const [remote, setRemote] = useState("");
  const [direction, setDirection] = useState("download");
  const [folders, setFolders] = useState<{ name: string; path: string }[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [confirm, setConfirm] = useState<{
    action: "account.remove" | "task.remove";
    id: string;
    name: string;
    failure?: string;
    uncertain?: boolean;
  } | null>(null);
  const disconnecting = confirm?.action === "account.remove";
  const targetPresent = disconnecting
    ? state.accounts.some(item => item.id === confirm?.id)
    : state.tasks.some(item => item.id === confirm?.id);
  const removalLabel = tr(disconnecting ? "disconnect" : "removeTask");

  const connectionsQuery = useQuery({
    queryKey: ["external-connections"],
    queryFn: () => request<Connection[]>("external/connections"),
    enabled: dialog !== null && step === 1,
  });
  const linkedConnections =
    connectionsQuery.data?.filter((c) => c.provider === (provider === "drive" ? "google" : provider)) ?? [];
  const selectedConnectionId = connectionId || linkedConnections[0]?.id || "";
  async function perform(body: Record<string, unknown>) {
    setBusy(true);
    setError("");
    try {
      const result = await api<{ id?: string }>(body);
      const refreshed = await query.refetch();
      if (!mounted.current) return;
      setDialog(null);
      setConfirm(null);
      setConnectionId("");
      if (body.action === "account.save" && result.id) select(result.id);
      if (body.action === "task.create" && result.id) select(String(body.account), result.id);
      if (body.action === "task.remove") {
        const owner = state.tasks.find((task) => task.id === body.id)?.account;
        if (owner) select(owner);
      }
      if (body.action === "account.remove") {
        const updated = refreshed.data ?? state;
        const nextTask = updated.tasks.find((task) => task.account !== body.id);
        const nextAccount = updated.accounts.find((item) => item.id !== body.id);
        select(nextTask?.account ?? nextAccount?.id ?? "", nextTask?.id);
      }
    } catch (e) {
      if (!mounted.current) return;
      if (confirm && body.action === confirm.action) {
        const status = (e as { status?: number }).status;
        const uncertain = status === 0 || status === 408 || (status !== undefined && status >= 500);
        setConfirm({ ...confirm, failure: (e as Error).message, uncertain });
        if (uncertain) void query.refetch();
      } else setError((e as Error).message);
    } finally {
      if (mounted.current) setBusy(false);
    }
  }
  const grantCompletion = useRef<(id?: string) => void>(() => {});
  useEffect(() => {
    grantCompletion.current = (grantId) => {
      if (grantId) void connectAccount(grantId);
    };
  });
  const completeGrant = useCallback(
    (grantId?: string) => grantCompletion.current(grantId),
    [],
  );
  async function connectAccount(grantId: string) {
    setBusy(true);
    setError("");
    try {
      const result = await api<{ id: string }>({
        action: "account.save",
        id: reconnect?.id,
        provider,
        label:
          label.trim() ||
          linkedConnections.find((c) => c.id === selectedConnectionId)?.email ||
          (provider === "github" ? "GitHub" : provider === "drive" ? "Google Drive" : "Dropbox"),
        grantId,
      });
      const refreshed = await query.refetch();
      const existingTask = refreshed.data?.tasks.find((task) => task.account === result.id);
      select(result.id, existingTask?.id);
      setTaskAccount(result.id);
      if (reconnect) setDialog(null);
      else {
        setStep(2);
        setNewAccount(false);
      }
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  function openAccount(current: Account | null) {
    setReconnect(current);
    setProvider(current?.provider === "github" ? "github" : current?.provider === "dropbox" ? "dropbox" : "drive");
    setLabel(current?.label ?? "");
    setConnectionId("");
    setTaskAccount("");
    setStep(1);
    setNewAccount(!!current || !state.accounts.length);
    setName("");
    setLocal("");
    setRemote("");
    setRemoteChosen(false);
    setDirection("download");
    setError("");
    setDialog("account");
  }
  const chosenAccount = state.accounts.find((a) => a.id === taskAccount);
  const isGitHub = chosenAccount?.provider === "github";
  async function browse(kind: "local" | "remote", path: string) {
    setBusy(true);
    setError("");
    try {
      const data = await api<{
        folders: { name: string; path: string }[];
        selectable?: boolean;
      }>({
        action: kind === "local" ? "local.folders" : "folders",
        account: taskAccount,
        path,
      });
      setBrowsePath(path);
      setFolders(data.folders);
      setCanChoose(kind === "remote" || !!data.selectable);
      setPicker(kind);
      setFolderName("");
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  async function createFolder() {
    setBusy(true);
    setError("");
    try {
      const result = await api<{ path: string }>({
        action: "local.mkdir",
        path: browsePath,
        name: folderName,
      });
      await queryClient.invalidateQueries({ queryKey: ["cloud-local-tree"] });
      await browse("local", result.path);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  const tasks = state.tasks.filter((t) => t.account === account?.id);
  const history = state.history.filter((h) => h.task === selectedTask?.id);
  function addTask() {
    if (!account) return;
    setTaskAccount(account.id);
    setStep(2);
    setReconnect(null);
    setRemoteChosen(false);
    setName("");
    setLocal("");
    setRemote("");
    setDirection("download");
    setFolders([]);
    setError("");
    setDialog("task");
  }
  return (
    <WaitingSurface busy={query.isPending || (busy && !dialog && !confirm)}>
      <div className="page-heading">
        <div>
          <h1>{tr("title")}</h1>
          <p className="muted">{tr("subtitle")}</p>
        </div>
        <Button
          title={tr("addTask")}
          aria-label={tr("addTask")}
          onClick={() => openAccount(null)}
        >
          <Icon path={mdiPlus} />
        </Button>
      </div>
      {((error && !dialog && !confirm) || query.error) && (
        <Notice error>{error || query.error?.message}</Notice>
      )}
      <div className="section-layout settings-page cloud-sync-settings">
        <SectionNav
          label={tr("title")}
          objects
          tabs={false}
          value={selectedTask?.id ?? (account ? "account:" + account.id : "")}
          onChange={(id) => {
            if (id.startsWith("account:")) select(id.slice(8));
            else {
              const task = state.tasks.find((item) => item.id === id);
              if (task) select(task.account, task.id);
            }
            setError("");
          }}
          items={[
            ...state.tasks.map((t) => ({
              id: t.id,
              title: t.name,
              group: tr("tasks"),
              note: `${providerLabel(state.accounts.find((a) => a.id === t.account)?.provider)} · ${tr(taskStatus(t))}`,
              tone: t.error
                ? ("danger" as const)
                : t.paused
                  ? ("idle" as const)
                  : t.status === "running"
                    ? ("busy" as const)
                    : t.retry_at || t.recovery
                      ? ("warn" as const)
                      : ("ok" as const),
            })),
            ...state.accounts.map((item) => ({
              id: "account:" + item.id,
              title: item.label,
              group: tr("accounts"),
              note: `${providerLabel(item.provider)} · ${tr("taskCount", {count: state.tasks.filter((task) => task.account === item.id).length})}`,
              icon: providerIcon(item.provider),
              tone: item.error ? ("danger" as const) : undefined,
            })),
          ]}
          footer={
            <Button onClick={() => openAccount(null)}>
              <Icon path={mdiPlus} />
              {tr("addTask")}
            </Button>
          }
        />
        <div className="settings-content">
          <div className="general-settings">
            {account ? (
              <>
                <section className="surface">
                  <div className="page-heading">
                    <div>
                      <h2>{selectedTask?.name || account.label}</h2>
                      <p className="muted">{providerLabel(account.provider)} · {account.label}</p>
                    </div>
                    <div className="actions">
                      {selectedTask && (
                        <>
                          <Button
                            disabled={busy}
                            title={tr(
                              selectedTask.paused && !selectedTask.recovery
                                ? "resume"
                                : "pause",
                            )}
                            aria-label={tr(
                              selectedTask.paused && !selectedTask.recovery
                                ? "resume"
                                : "pause",
                            )}
                            onClick={() =>
                              void perform({
                                action:
                                  selectedTask.paused && !selectedTask.recovery
                                    ? "task.resume"
                                    : "task.pause",
                                id: selectedTask.id,
                              })
                            }
                          >
                            <Icon
                              path={
                                selectedTask.paused && !selectedTask.recovery
                                  ? mdiPlay
                                  : mdiPause
                              }
                            />
                          </Button>
                          <Button
                            disabled={busy || selectedTask.status === "running"}
                            title={tr("run")}
                            aria-label={tr("run")}
                            onClick={() =>
                              void perform({
                                action: "task.run",
                                id: selectedTask.id,
                              })
                            }
                          >
                            <Icon path={mdiSync} />
                          </Button>
                          <Button
                            disabled={busy || selectedTask.status === "running"}
                            title={tr("removeTask")}
                            aria-label={tr("removeTask")}
                            onClick={() =>
                              setConfirm({
                                action: "task.remove",
                                id: selectedTask.id,
                                name: selectedTask.name,
                              })
                            }
                          >
                            <Icon path={mdiDeleteOutline} />
                          </Button>
                        </>
                      )}
                      <Button
                        title={tr("addTask")}
                        aria-label={tr("addTask")}
                        onClick={addTask}
                      >
                        <Icon path={mdiPlus} />
                      </Button>
                    </div>
                  </div>
                  {selectedTask ? (
                    <>
                      {selectedTask.direction === "github" && <>
                        <p>{tr("github")}</p>
                        <dl className="cloud-review"><dt>{tr("repositoryBranch")}</dt><dd>{selectedTask.branch || "—"}</dd><dt>{tr("repositorySchedule")}</dt><dd>{tr("repositoryScheduleHelp")}</dd></dl>
                        <p className="muted">{tr("repositoryHelp")}</p>
                      </>}
                      <div className="cloud-paths">
                        <div>
                          <span className="field-label">{tr("local")}</span>
                          <LocalPath path={selectedTask.local} />
                        </div>
                        <Icon
                          path={
                            selectedTask.direction === "both"
                              ? mdiSwapHorizontal
                              : selectedTask.direction === "upload"
                                ? mdiArrowRight
                                : mdiArrowLeft
                          }
                        />
                        <div>
                          <span className="field-label">{tr("remote")}</span>
                          <p>
                            {selectedTask.remote
                              ? (selectedTask.direction === "github" ? "" : "/") + selectedTask.remote
                              : tr("cloudRoot")}
                          </p>
                        </div>
                      </div>
                      <dl className="cloud-review">
                        <dt>{tr("direction")}</dt>
                        <dd>{tr(selectedTask.direction)}</dd>
                        <dt>{tr("status")}</dt>
                        <dd>
                          {tr(taskStatus(selectedTask))}
                        </dd>
                        {!!selectedTask.retry_at && (
                          <>
                            <dt>{tr("nextRetry")}</dt>
                            <dd>
                              {new Date(
                                selectedTask.retry_at * 1000,
                              ).toLocaleString()}
                            </dd>
                          </>
                        )}
                        <dt>{tr("lastSync")}</dt>
                        <dd>
                          {selectedTask.last_sync
                            ? new Date(
                                selectedTask.last_sync * 1000,
                              ).toLocaleString()
                            : tr("notYet")}
                        </dd>
                      </dl>
                      <TaskProgress translate={tr} task={selectedTask} disconnected={query.isError} fetchedAt={query.dataUpdatedAt} />
                      {selectedTask.error && (
                        <Notice error>{selectedTask.error}</Notice>
                      )}
                    </>
                  ) : (
                    <p className="muted">{tasks.length ? tr("taskCount", {count: tasks.length}) : tr("noTasks")}</p>
                  )}
                </section>
                <section className="surface cloud-connection-section">
                  <div className="page-heading">
                    <h3>{tr("accountStep")}</h3>
                    <div className="actions">
                      <Button
                        title={tr("reconnect")}
                        aria-label={tr("reconnect")}
                        onClick={() => openAccount(account)}
                      >
                        <Icon path={mdiLinkVariant} />
                      </Button>
                      <Button
                        disabled={busy || tasks.length > 0}
                        title={tr("disconnect")}
                        aria-label={tr("disconnect")}
                        onClick={() =>
                          setConfirm({
                            action: "account.remove",
                            id: account.id,
                            name: account.label,
                          })
                        }
                      >
                        <Icon path={mdiDeleteOutline} />
                      </Button>
                    </div>
                  </div>
                  <p className="cloud-account-summary">
                    <Icon path={providerIcon(account.provider)} />
                    {account.label}
                  </p>
                  {account.error && <Notice error>{account.error}</Notice>}
                </section>
                {selectedTask && (
                  <section className="surface cloud-history">
                    <h3>{tr("history")}</h3>
                    {!history.length && (
                      <p className="muted">{tr("noHistory")}</p>
                    )}
                    <ol>
                      {history.map((h) => (
                        <li key={h.id}>
                          <time dateTime={new Date(h.at * 1000).toISOString()}>
                            {new Date(h.at * 1000).toLocaleString()}
                          </time>
                          <span>{h.message}</span>
                        </li>
                      ))}
                    </ol>
                  </section>
                )}
              </>
            ) : (
              <section className="surface">
                <h2>{tr(state.accounts.length ? "selectionUnavailable" : "noAccounts")}</h2>
                <p>{tr(state.accounts.length ? "chooseSelection" : "welcomeBody")}</p>
                {!state.accounts.length && <Button onClick={() => openAccount(null)}>{tr("addAccount")}</Button>}
              </section>
            )}
          </div>
        </div>
      </div>
      <Dialog.Root
        open={dialog !== null}
        onOpenChange={(open) => {
          if (!open && !busy) {
            setDialog(null);
            setPicker(null);
          }
        }}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="dialog-overlay" />
          <DialogContent
            busy={busy}
            className="settings-dialog cloud-sync-dialog"
            onEscapeKeyDown={(event) => {
              if ((event.target as HTMLElement).closest('[data-repository-open="true"]')) {
                event.preventDefault();
                return;
              }
              // The folder picker is an inner view of the wizard: Escape returns to the form.
              if (picker && !busy) {
                event.preventDefault();
                setPicker(null);
              }
            }}
            dirty={
              !!local ||
              remoteChosen ||
              !!name ||
              label !== (reconnect?.label ?? "") ||
              direction !== "download"
            }
            header={
              <>
                {" "}
                <div className="dialog-heading">
                  <Dialog.Title>
                    {tr(reconnect ? "reconnect" : "addTask")}
                  </Dialog.Title>
                </div>
                <Dialog.Description>
                  {tr(reconnect ? "driveAccountHelp" : "wizardHelp")}
                </Dialog.Description>{" "}
              </>
            }
            footer={
              <div className="actions">
                {picker ? (
                  <>
                    {" "}
                    <Button onClick={() => setPicker(null)} disabled={busy}>
                      {tr("cancel")}
                    </Button>
                    <Button
                      className="primary"
                      disabled={busy || !canChoose}
                      onClick={() => {
                        if (picker === "local") setLocal(browsePath);
                        else {
                          setRemote(browsePath);
                          setRemoteChosen(true);
                        }
                        setPicker(null);
                      }}
                    >
                      {tr("selectFolder")}
                    </Button>{" "}
                  </>
                ) : (
                  <>
                    {" "}
                    <Button
                      type="button"
                      disabled={busy}
                      onClick={() => setDialog(null)}
                      data-dialog-cancel
                    >
                      {tr("cancel")}
                    </Button>
                    {step > (dialog === "task" ? 2 : 1) && (
                      <Button
                        type="button"
                        disabled={busy}
                        onClick={() => setStep(step - 1)}
                      >
                        {tr("back")}
                      </Button>
                    )}
                    {(step > 1 || (!newAccount && !reconnect)) && (
                      <Button
                        className="primary"
                        type="submit"
                        form="cloud-sync-wizard"
                        disabled={
                          busy ||
                          (step === 1 && !taskAccount) ||
                          (step === 2 && (!local || !remoteChosen))
                        }
                      >
                        {tr(step === 3 ? "start" : "next")}
                      </Button>
                    )}{" "}
                  </>
                )}
              </div>
            }
            variant="form"
            intent="edit"
          >
            {!reconnect && (
              <ol className="cloud-steps">
                {["accountStep", "setupStep", "reviewStep"].map((key, i) => (
                  <li
                    key={key}
                    aria-current={step === i + 1 ? "step" : undefined}
                  >
                    <span>{i + 1}</span>
                    {tr(key)}
                  </li>
                ))}
              </ol>
            )}
            {error && <Notice error>{error}</Notice>}
            {picker ? (
              <div className="folder-picker">
                <div className="folder-picker-heading">
                  {picker === "remote" && (
                    <>
                      <Button
                        title={tr("up")}
                        aria-label={tr("up")}
                        disabled={busy || !browsePath}
                        onClick={() =>
                          void browse(
                            picker,
                            browsePath.split("/").slice(0, -1).join("/"),
                          )
                        }
                      >
                        <Icon path={mdiArrowUp} />
                      </Button>
                    </>
                  )}
                  <strong>
                    {picker === "local" ? tr("local") : (chosenAccount?.provider === "dropbox" ? "Dropbox" : "Google Drive")}
                  </strong>
                  <span className="cloud-break">
                    {browsePath ||
                      tr(picker === "local" ? "locations" : "cloudRoot")}
                  </span>
                </div>
                {picker === "local" ? (
                  <LocalFolderTree
                    selected={browsePath}
                    onSelect={(path) => void browse("local", path)}
                  />
                ) : (
                  <>
                    {" "}
                    <ul className="folder-picker-list">
                      {folders.map((f) => (
                        <li key={f.path}>
                          <button
                            type="button"
                            disabled={busy}
                            onClick={() => void browse(picker, f.path)}
                          >
                            <Icon path={mdiFolderOutline} />
                            <span>{f.name}</span>
                          </button>
                        </li>
                      ))}
                      {!folders.length && (
                        <li className="folder-empty">{tr("noFolders")}</li>
                      )}
                    </ul>
                  </>
                )}
                {picker === "local" && canChoose && (
                  <div className="cloud-new-folder">
                    <label>
                      {tr("folderName")}
                      <input
                        value={folderName}
                        maxLength={255}
                        onChange={(e) => setFolderName(e.target.value)}
                      />
                    </label>
                    <Button
                      title={tr("newFolder")}
                      aria-label={tr("newFolder")}
                      disabled={
                        busy ||
                        !folderName.trim() ||
                        /[\/\\]/.test(folderName) ||
                        [".", ".."].includes(folderName)
                      }
                      onClick={() => void createFolder()}
                    >
                      <Icon path={mdiPlus} />
                    </Button>
                  </div>
                )}
              </div>
            ) : (
              <form
                id="cloud-sync-wizard"
                onSubmit={(e) => {
                  e.preventDefault();
                  if (step === 2) setStep(3);
                  else if (step === 3)
                    void perform({
                      action: "task.create",
                      account: taskAccount,
                      name,
                      local,
                      remote,
                      direction: isGitHub ? "github" : direction,
                    });
                  else if (taskAccount && !newAccount) setStep(2);
                }}
              >
                {step === 1 && (
                  <>
                    {!reconnect && (
                      <label>
                        {tr("accountStep")}
                        <select
                          value={newAccount ? "new" : taskAccount}
                          onChange={(e) => {
                            setNewAccount(e.target.value === "new");
                            setRemote("");
                            setRemoteChosen(false);
                            setTaskAccount(
                              e.target.value === "new" ? "" : e.target.value,
                            );
                          }}
                        >
                          <option value="" disabled>
                            {tr("chooseAccount")}
                          </option>
                          {state.accounts
                            .filter((a) => a.provider === "drive" || a.provider === "dropbox" || a.provider === "github")
                            .map((a) => (
                              <option key={a.id} value={a.id}>
                                {a.label}
                              </option>
                            ))}
                          <option value="new">{tr("addAccount")}</option>
                        </select>
                      </label>
                    )}
                    {(newAccount || reconnect) && (
                      <>
                        <label>
                          {tr("provider")}
                          <select value={provider} disabled={!!reconnect} onChange={(event) => {
                            setProvider(event.target.value as "drive" | "dropbox" | "github"); setConnectionId("");
                          }}>
                            <option value="drive">Google Drive</option>
                            <option value="dropbox">Dropbox</option>
<option value="github">GitHub</option>
                          </select>
                        </label>
                        <label>
                          {tr("connectionName")}
                          <input
                            value={label}
                            onChange={(e) => setLabel(e.target.value)}
                            maxLength={100}
                          />
                        </label>
                        {linkedConnections.length ? (
                          <label>
                            {tr("linkedAccount")}
                            <select
                              value={selectedConnectionId}
                              onChange={(e) => setConnectionId(e.target.value)}
                            >
                              {linkedConnections.map((c) => (
                                <option key={c.id} value={c.id}>
                                  {c.email || c.name}
                                </option>
                              ))}
                            </select>
                          </label>
                        ) : (
                          <p>
                            {tr("noLinkedAccounts")}{" "}
                            <a href="/profile/connections">
                              {tr("profileConnections")}
                            </a>
                          </p>
                        )}
                        <p className="muted">{tr("connectionOnly")}</p>
                        {selectedConnectionId && (
                          <ProviderConnect
                            key={provider + selectedConnectionId}
                            providerId={provider === "drive" ? "google" : provider}
                            grant={{
                              connectionId: selectedConnectionId,
                              consumer: "cloud-sync",
                              capability: provider === "github" ? "github-repositories" : provider === "drive" ? "google-drive" : "dropbox-files",
                            }}
                            onComplete={completeGrant}
                          />
                        )}
                      </>
                    )}
                  </>
                )}
                {step === 2 && (
                  <>
                    <p className="cloud-account-summary">
                      <Icon path={providerIcon(chosenAccount?.provider ?? provider)} />
                      {chosenAccount?.label}
                    </p>
                    <label>
                      {tr("taskName")}
                      <input
                        value={name}
                        onChange={(e) => setName(e.target.value)}
                        maxLength={100}
                        placeholder={tr("optionalName")}
                      />
                    </label>
                    {isGitHub && <>
                      <RepositoryPicker key={taskAccount} account={taskAccount} value={remote} onChange={(value) => {setRemote(value);setRemoteChosen(!!value);}} />
                      <p className="muted">{tr("repositoryScheduleHelp")}</p>
                      <p className="muted">{tr("repositoryHelp")}</p>
                    </>}
                    <div className="cloud-folder-pair">
                      {(isGitHub ? ["local"] as const : ["remote", "local"] as const).map((kind) => (
                        <div className="folder-field" key={kind}>
                          <span className="field-label">{tr(kind)}</span>
                          <button
                            className="folder-field-trigger"
                            type="button"
                            onClick={() =>
                              void browse(
                                kind,
                                kind === "local" ? local : remote,
                              )
                            }
                          >
                            <Icon
                              path={
                                kind === "local"
                                  ? mdiFolderOutline
                                  : providerIcon(chosenAccount?.provider ?? provider)
                              }
                            />
                            <span>
                              {kind === "local"
                                ? local || tr("selectFolder")
                                : remoteChosen
                                  ? "/" + remote
                                  : tr("selectFolder")}
                            </span>
                          </button>
                        </div>
                      ))}
                    </div>
                    {!isGitHub && <label>
                      {tr("direction")}
                      <select
                        value={direction}
                        onChange={(e) => setDirection(e.target.value)}
                      >
                        <option value="download">{tr("download")}</option>
                        <option value="upload">{tr("upload")}</option>
                        <option value="both">{tr("both")}</option>
                      </select>
                    </label>}
                    <p className="muted">{tr(isGitHub ? "repositoryEmptyFolder" : "taskHelp")}</p>
                  </>
                )}
                {step === 3 && (
                  <>
                    <dl className="cloud-review">
                      <dt>{tr("accountStep")}</dt>
                      <dd>{chosenAccount?.label}</dd>
                      <dt>{tr("remote")}</dt>
                      <dd>/{remote}</dd>
                      <dt>{tr("local")}</dt>
                      <dd>{local}</dd>
                      <dt>{tr("direction")}</dt>
                      <dd>{tr(isGitHub ? "github" : direction)}</dd>
                    </dl>
                    <Notice>
                      {tr(isGitHub ? "repositoryHelp" : direction === "both" ? "bothHelp" : "copyHelp")}
                    </Notice>
                  </>
                )}
              </form>
            )}
          </DialogContent>
        </Dialog.Portal>
      </Dialog.Root>
      <Dialog.Root
        open={!!confirm}
        onOpenChange={(open) => {
          if (!open && !busy) setConfirm(null);
        }}
      >
        <Dialog.Portal>
          <Dialog.Overlay className="dialog-overlay" />
          <DialogContent
            busy={busy}
            message={tr(disconnecting ? "disconnecting" : "removingTask")}
            className="settings-dialog confirm-dialog"
            header={
              <>
                {" "}
                <Dialog.Title>{removalLabel}</Dialog.Title>
                <Dialog.Description>
                  <strong style={{ overflowWrap: "anywhere" }}>{confirm?.name}</strong>
                  <br />
                  {tr("preserveFiles")}
                </Dialog.Description>{" "}
              </>
            }
            footer={
              <div className="actions">
                <Button
                  disabled={busy}
                  onClick={() => setConfirm(null)}
                  data-dialog-cancel
                >
                  {tr("cancel")}
                </Button>
                <Button
                  className="danger"
                  disabled={busy || !targetPresent || confirm?.uncertain || query.isError}
                  onClick={() => confirm && void perform({ action: confirm.action, id: confirm.id })}
                >
                  {confirm?.failure ? tr(disconnecting ? "retryDisconnect" : "retryRemove") : removalLabel}
                </Button>
              </div>
            }
            variant="compact"
            intent="confirm"
            dirty={false}
          >
            {!busy && confirm && (
              !targetPresent || query.isError || confirm.uncertain ? (
                <Notice error>{confirm.failure} {tr("checkRemoval")}</Notice>
              ) : confirm.failure && (
                <Notice error>{confirm.failure}</Notice>
              )
            )}
          </DialogContent>
        </Dialog.Portal>
      </Dialog.Root>
    </WaitingSurface>
  );
}
registerModule({
  id: "cloud-sync",
  title: tr("title"),
  path: "/cloud-sync",
  icon: mdiCloudSyncOutline,
  component: CloudSyncPage,
});
