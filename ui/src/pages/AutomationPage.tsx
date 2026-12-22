import { useCallback, useEffect, useId, useMemo, useState } from "react";
import { toast } from "sonner";
import { ConfirmDestructive } from "@/components/ConfirmDestructive";
import { DisabledReason } from "@/components/DisabledReason";
import { EmptyState } from "@/components/EmptyState";
import { HooksCard } from "@/components/HooksCard";
import { BroadcastTemplateEditor } from "@/components/BroadcastTemplateEditor";
import { RecurringCalendar } from "@/components/RecurringCalendar";
import { McpAccessCard } from "@/components/McpAccessCard";
import { useConfirm } from "@/hooks/useConfirm";
import {
  AlertTriangle,
  Bell,
  Bot,
  CalendarClock,
  Loader2,
  Webhook,
  Pencil,
  Plus,
  Send,
  Trash2,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { BrowserAlertsCard } from "@/components/BrowserAlertsCard";
import { PageHeader } from "@/components/AppLayout";
import { Stat } from "@/components/signature/Stat";
import { useLiveData } from "@/hooks/useLiveData";
import { http } from "@/lib/api";
import { timestamp } from "@/lib/format";
import { useT, type Translator, type TranslationKey } from "@/lib/i18n";
import {
  SCHEDULE_ACTIONS,
  isPlaylistAction,
  isStartAction,
  scheduleActionLabel,
  type ScheduleAction,
} from "@/lib/scheduleActions";
import { formForAction, scheduleBlock } from "@/features/automation/scheduleCreate";

export type AlertFormat = "json" | "discord" | "slack";
export type AlertSeverity = "info" | "warning" | "critical";

export interface AlertRule {
  id: number;
  name: string;
  enabled: boolean;
  /** Always masked — the server never sends the real endpoint back. */
  url: string;
  format: AlertFormat;
  events: string[] | null;
  minSeverity: AlertSeverity;
  debounceSeconds: number;
  minIntervalSeconds: number;
  /** The operator saying they meant an endpoint on their own network.
   *
   *  Mirrors alerts.Rule.AllowPrivateTarget. The server refuses a LAN,
   *  loopback or metadata address without it and says so in the 400: "set
   *  allowPrivateTarget to permit a self-hosted endpoint on purpose". Until
   *  this field reached the dialog that message named a setting no screen could
   *  set, which on a self-hosted install -- notifying a box on the same LAN is
   *  the normal case here -- made the refusal a dead end rather than a prompt.
   *
   *  Optional because a server older than the field omits it, and absent has to
   *  read as off rather than as undefined-and-therefore-truthy. */
  allowPrivateTarget?: boolean;
  createdAt: string;
  updatedAt: string;
}

interface AlertStats {
  queued: number;
  dropped: number;
  coalesced: number;
  pending: number;
  sent: number;
  failed: number;
  retries: number;
  deferred: number;
  lastSent?: string;
  lastError?: string;
}

interface AlertsMeta {
  events: string[];
  formats: AlertFormat[];
  severities: AlertSeverity[];
  bounds: Record<string, number>;
  stats: AlertStats;
}


type ScheduleKind = "once" | "daily" | "weekly";

// "start" names two different things now -- starting destinations and starting
// the failover playlist -- so anything that asks "does this row turn something
// on?" has to ask it of both, and anything that renders a target has to know
// which kind of target the row has. Comparing against the bare string "start"
// is what gave playlist.start the stopped badge and the "every destination"
// subtitle, which is precisely what its validation forbids.


export interface Schedule {
  id: number;
  name: string;
  enabled: boolean;
  action: ScheduleAction;
  kind: ScheduleKind;
  destinationIds: number[] | null;
  /** The explicit "every destination" (app-council A54). The server refuses a
   *  start or stop that has neither this nor a destination list. Optional
   *  because a row from a server older than the field omits it. */
  allDestinations?: boolean;
  tz: string;
  atMinutes: number;
  days: number[] | null;
  runAt: string;
  graceSeconds: number;
  lastRunAt: string;
  createdAt: string;
  updatedAt: string;
  nextAt?: string;
  localTime: string;
}

interface ScheduleRun {
  id: number;
  name: string;
  action: ScheduleAction;
  fired: boolean;
  skipped: boolean;
  at: string;
  reason: string;
  targets?: number[];
  error?: string;
}

/* ---------------------------------------------------------------- labels */

/** Event types are stored strings, so the catalogue comes from the server and
 *  only the wording lives here. An unknown type still renders — as its own
 *  name — rather than vanishing from the picker. */
const EVENT_LABELS: Record<string, TranslationKey> = {
  "destination.down": "auto.destinationWentDown",
  "destination.recovered": "auto.destinationRecovered",
  "destination.falling_behind": "auto.destinationFallingBehindRealtime",
  "destination.caught_up": "auto.destinationKeepingUpAgain",
  "ingest.lost": "auto.evIngestLost",
  "ingest.recovered": "auto.evIngestRecovered",
  "failover.switched": "auto.failoverSwitchedSource",
  "audio.clipping": "auto.evAudioClipping",
  "disk.low": "auto.evDiskLow",
  "disk.recovered": "auto.evDiskRecovered",
  "loudness.out_of_compliance": "auto.loudnessOutOfCompliance",
  "loudness.recovered": "auto.loudnessBackInCompliance",
  "auth.login.failed": "auto.repeatedFailedSignIns",
  "auth.login.succeeded": "auto.evSignedIn",
  "auth.password.changed": "auto.adminPasswordChanged",
  "auth.token.created": "auth.tokenCreated",
  "auth.token.revoked": "auth.tokenRevoked",
  "settings.changed": "auto.evSettingsChanged",
  "clip.captured": "auto.evClipCaptured",
  "broadcast.fault": "auto.broadcastFault",
  "upgrade.staged": "auto.evUpgradeStaged",
  "upgrade.rolled_back": "auto.evUpgradeRolledBack",
  "debug.exported": "auto.evDebugExported",
  "alerts.rule_changed": "auto.evAlertRuleChanged",
  "mcp.action": "auto.evMCPAction",
  "delay.dumped": "auto.evDelayDumped",
  "destination.held": "auto.destinationHeld",
  "offload.stuck": "auto.offloadStuck",
  "ingest.autostopped": "auto.evIngestAutoStopped",
};

/** app-council A57: severity and payload format are stored machine values,
 *  shown through these maps so the table and the selects say the same
 *  translated word. An unknown value renders as itself rather than vanishing. */
const SEVERITY_LABELS: Record<AlertSeverity, TranslationKey> = {
  info: "timeline.severityInfo",
  warning: "timeline.severityWarning",
  critical: "timeline.severityCritical",
};

const severityLabel = (t: Translator, sv: string) =>
  sv in SEVERITY_LABELS ? t(SEVERITY_LABELS[sv as AlertSeverity]) : sv;

/** Discord and Slack are product names and stay as written in every locale. */
const formatLabel = (t: Translator, f: string) => {
  if (f === "json") return t("auto.formatPlainJson");
  if (f === "discord") return "Discord";
  if (f === "slack") return "Slack";
  return f;
};

/** The stored event name is the fallback: an unknown type renders as itself
 *  rather than vanishing from the picker. */
const eventLabel = (t: Translator, name: string) =>
  name in EVENT_LABELS ? t(EVENT_LABELS[name]) : name;

const WEEKDAY_KEYS: TranslationKey[] = [
  "auto.weekSun", "auto.weekMon", "auto.weekTue", "auto.weekWed",
  "auto.weekThu", "auto.weekFri", "auto.weekSat",
];

function hhmm(minutes: number): string {
  const m = Math.max(0, Math.min(1439, Math.round(minutes)));
  return `${String(Math.floor(m / 60)).padStart(2, "0")}:${String(m % 60).padStart(2, "0")}`;
}

function minutesOf(value: string): number {
  const [h, m] = value.split(":");
  const mins = Number(h) * 60 + Number(m);
  return Number.isFinite(mins) ? Math.max(0, Math.min(1439, mins)) : 0;
}

/** The browser's own zone, offered as the default so nobody has to know that
 *  an empty zone means UTC on the server. */
function browserZone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
  } catch {
    return "UTC";
  }
}

/** `runAt` moves over the wire as UTC RFC3339; <input type="datetime-local">
 *  speaks local wall clock with no zone at all. */
function toLocalInput(iso: string): string {
  const d = new Date(iso);
  if (!iso || Number.isNaN(d.getTime())) return "";
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

/** "" for an instant that has not been chosen, NOT the epoch.
 *
 *  `new Date(0).toISOString()` was the old answer and it is what made an
 *  unset one-shot indistinguishable from a chosen one: it survives the
 *  server's Validate, stores as 0, and reads back as unset -- so the schedule
 *  saved, toasted success, and could never fire. An empty string is a value
 *  `runAtUnset` can recognise; `save()` is what turns it back into a wire
 *  value, because the field is a time.Time on the server and cannot take "". */
function fromLocalInput(value: string): string {
  if (!value) return "";
  const d = new Date(value);
  return Number.isNaN(d.getTime()) ? "" : d.toISOString();
}

function describeSchedule(t: Translator, s: Schedule): string {
  const zone = s.tz || "UTC";
  const time = s.localTime || hhmm(s.atMinutes);
  switch (s.kind) {
    case "daily":
      return t("auto.describeDaily", { time, zone });
    case "weekly": {
      const days = (s.days ?? [])
        .map((d) => (WEEKDAY_KEYS[d] ? t(WEEKDAY_KEYS[d]) : String(d)))
        .join(", ");
      return t("auto.describeWeekly", { days: days || t("auto.noDays"), time, zone });
    }
    default:
      return t("auto.describeOnce", { at: timestamp(s.runAt) });
  }
}

const errText = (err: unknown, fallback: string) =>
  err instanceof Error && err.message ? err.message : fallback;

/* ================================================================== page */

/** Alerting and scheduling: the two things that run when nobody is watching.
 *
 *  Both halves are deliberately on one page — an operator setting up an
 *  unattended stream wants "tell me when it breaks" and "start it at seven"
 *  in the same sitting. */
/** The tabs, so ?tab= can only name one that exists. */
const AUTOMATION_TABS = ["alerts", "schedules", "hooks", "mcp"] as const;

function runOutcomeVariant(r: ScheduleRun): "down" | "live" | "outline" {
  if (r.error) return "down";
  return r.fired ? "live" : "outline";
}

function runOutcomeLabel(t: Translator, r: ScheduleRun): string {
  if (r.error) return t("auto.runError");
  return r.fired ? t("auto.fired") : t("auto.skipped");
}

/** A schedule save or delete's `warnings`, in the server's words: an event
 *  page the change could not withdraw (Facebook has no cancel call), or a
 *  one-time schedule beyond Facebook's seven-day horizon. */
function sayScheduleWarnings(res: { warnings?: string[] } | undefined): void {
  for (const w of res?.warnings ?? []) toast.warning(w, { duration: 15000 });
}

export function AutomationPage() {
  const t = useT();
  // ?tab=mcp is where the System page's MCP status line and the docs point.
  // Read once, from the location, for the first tab only.
  const [initialTab] = useState(() => {
    const linked = new URLSearchParams(window.location.search).get("tab") ?? "";
    return (AUTOMATION_TABS as readonly string[]).includes(linked) ? linked : "alerts";
  });
  const [rules, setRules] = useState<AlertRule[]>([]);
  const [meta, setMeta] = useState<AlertsMeta | null>(null);
  const [schedules, setSchedules] = useState<Schedule[]>([]);
  const [runs, setRuns] = useState<ScheduleRun[]>([]);
  const [loading, setLoading] = useState(true);
  // Whether the last full read failed. It exists because a `.catch` that only
  // toasts leaves four empty lists behind, and an empty list here is a
  // positive claim: "no alert rules", "no schedules", "Sent 0, Failed 0". The
  // toast is gone in five seconds and the false claims stay for the session.
  const [loadFailed, setLoadFailed] = useState(false);

  const [ruleDraft, setRuleDraft] = useState<AlertRule | null>(null);
  const [scheduleDraft, setScheduleDraft] = useState<Schedule | null>(null);

  const load = useCallback((quiet = false) => {
    Promise.all([
      http.get<AlertRule[]>("/alerts/rules"),
      http.get<AlertsMeta>("/alerts/meta"),
      http.get<Schedule[]>("/schedules"),
      http.get<ScheduleRun[]>("/schedules/runs"),
    ])
      .then(([r, m, s, runList]) => {
        setRules(r ?? []);
        setMeta(m);
        setSchedules(s ?? []);
        setRuns(runList ?? []);
        setLoadFailed(false);
      })
      .catch((err) => {
        setLoadFailed(true);
        // The refresher passes `quiet`: the banner is already on screen and
        // does not need a toast every fifteen seconds to say so again.
        if (!quiet) toast.error(errText(err, t("auto.couldNotLoadAutomationSettings")));
      })
      .finally(() => setLoading(false));
  }, [t]);

  useEffect(load, [load]);

  // The scheduler sweeps every 20 s, so the "next fire" column and the run log
  // go stale on their own. Cheap reads, and the alternative is a page that
  // quietly lies about when the stream starts.
  //
  // All four reads, not two. When the refresher only re-read schedules and
  // runs, one failed load left Alerts empty until a browser reload while
  // Schedules repopulated on the next tick and looked healthy -- so the half
  // of the page that was lying was the half with nothing to suggest it.
  useEffect(() => {
    const t = window.setInterval(() => load(true), 15000);
    return () => window.clearInterval(t);
  }, [load]);

  return (
    <div className="p-3">
      <PageHeader
        title={t("auto.title")}
        subtitle={t("auto.subtitle")}
      />

      {loading ? (
        <div className="flex justify-center py-10">
          <Loader2 className="h-4 w-4 animate-spin text-muted-foreground" />
        </div>
      ) : (
        <Tabs defaultValue={initialTab}>
          <TabsList>
            <TabsTrigger value="alerts">
              <Bell className="h-3.5 w-3.5" /> {t("auto.tabAlerts")}
            </TabsTrigger>
            <TabsTrigger value="schedules">
              <CalendarClock className="h-3.5 w-3.5" /> {t("auto.schedules")}
            </TabsTrigger>
            {/* A sibling of Alerts, not a mode of it. An alert is for a person
                and coalesces; a hook is for a script and must not. */}
            <TabsTrigger value="hooks">
              <Webhook className="h-3.5 w-3.5" /> {t("auto.tabWebhooks")}
            </TabsTrigger>
            {/* AI assistant access. Here rather than under Settings because it
                is the same kind of thing as a webhook: a way for something
                outside to act on this server, opted into per install. */}
            <TabsTrigger value="mcp">
              <Bot className="h-3.5 w-3.5" /> {t("auto.tabMcp")}
            </TabsTrigger>
          </TabsList>

          <TabsContent value="alerts">
            <AlertRules
              rules={rules}
              meta={meta}
              loadFailed={loadFailed}
              onReload={load}
              onEdit={setRuleDraft}
              onNew={() =>
                setRuleDraft({
                  id: 0,
                  name: "",
                  enabled: true,
                  url: "",
                  format: "json",
                  events: [],
                  minSeverity: "info",
                  debounceSeconds: 10,
                  minIntervalSeconds: 30,
                  // Off, like the server's own default. The opt-in is the point
                  // of the guard: it has to be a thing somebody chose.
                  allowPrivateTarget: false,
                  createdAt: "",
                  updatedAt: "",
                })
              }
            />
            <div className="mt-3">
              <BrowserAlertsCard />
            </div>
          </TabsContent>

          <TabsContent value="schedules">
            <Schedules
              schedules={schedules}
              runs={runs}
              loadFailed={loadFailed}
              onReload={load}
              onEdit={setScheduleDraft}
              onNew={() =>
                setScheduleDraft({
                  id: 0,
                  name: "",
                  enabled: true,
                  action: "start",
                  kind: "daily",
                  destinationIds: [],
                  // Off, so "every destination" is something the operator
                  // ticks rather than what an untouched form means (A54).
                  allDestinations: false,
                  tz: browserZone(),
                  atMinutes: 19 * 60,
                  days: [1, 2, 3, 4, 5],
                  // Empty, not the epoch. A blank form must not look like a
                  // one-shot somebody scheduled for 1 January 1970.
                  runAt: "",
                  graceSeconds: 300,
                  lastRunAt: "",
                  createdAt: "",
                  updatedAt: "",
                  localTime: "19:00",
                })
              }
            />
          </TabsContent>
          <TabsContent value="hooks">
            <HooksCard />
          </TabsContent>

          <TabsContent value="mcp">
            <McpAccessCard />
          </TabsContent>
        </Tabs>
      )}

      {ruleDraft && meta && (
        <RuleDialog
          draft={ruleDraft}
          meta={meta}
          onClose={() => setRuleDraft(null)}
          onSaved={() => {
            setRuleDraft(null);
            load();
          }}
        />
      )}

      {scheduleDraft && (
        <ScheduleDialog
          draft={scheduleDraft}
          onClose={() => setScheduleDraft(null)}
          onSaved={() => {
            setScheduleDraft(null);
            load();
          }}
        />
      )}
    </div>
  );
}

/* --------------------------------------------------------------- alerts */

function AlertRules({
  rules,
  meta,
  loadFailed,
  onReload,
  onEdit,
  onNew,
}: Readonly<{
  rules: AlertRule[];
  meta: AlertsMeta | null;
  loadFailed: boolean;
  onReload: () => void;
  onEdit: (r: AlertRule) => void;
  onNew: () => void;
}>) {
  const t = useT();
  const [testing, setTesting] = useState<number | null>(null);

  const toggle = async (r: AlertRule, enabled: boolean) => {
    try {
      await http.put<AlertRule>(`/alerts/rules/${r.id}`, { enabled });
      onReload();
    } catch (err) {
      toast.error(errText(err, t("auto.couldNotChangeTheRule")));
    }
  };

  const confirmDelete = useConfirm<AlertRule>();

  const remove = async (r: AlertRule) => {
    try {
      await http.del(`/alerts/rules/${r.id}`);
      toast.success(t("auto.ruleDeleted"));
      onReload();
    } catch (err) {
      toast.error(errText(err, t("auto.couldNotDeleteTheRule")));
    }
  };

  // The button this whole feature lives or dies by: nobody trusts a webhook
  // they have not seen fire, and a rule that is never tested is a rule that
  // discovers it is misconfigured during the outage it was meant to report.
  const test = async (r: AlertRule) => {
    setTesting(r.id);
    try {
      await http.post(`/alerts/rules/${r.id}/test`, {});
      toast.success(t("auto.testDelivered", { name: r.name }));
    } catch (err) {
      toast.error(errText(err, t("auto.theEndpointDidNotAccept")));
    } finally {
      setTesting(null);
    }
  };

  const stats = meta?.stats;

  return (
    <div className="grid gap-3 lg:grid-cols-[minmax(0,1fr)_16rem]">
      <Card>
        <CardHeader className="flex-row items-center justify-between">
          <CardTitle>{t("auto.webhookRules")}</CardTitle>
          <Button size="sm" onClick={onNew}>
            <Plus /> {t("auto.newRuleButton")}
          </Button>
        </CardHeader>
        <CardContent className="px-0 pb-0">
          {/* The failure branch comes FIRST, because the empty state below it
              is a positive claim -- "this install has no alert rules" -- and a
              read that never answered has not earned it. This is a warning
              rather than a control: nothing here can make the read succeed,
              and the operator's mistake is believing an answer they were never
              given. */}
          {loadFailed && (
            <div className="flex items-start gap-1.5 px-3 py-8 text-center text-sm text-warn">
              <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" />
              <span className="text-left">{t("auto.rulesUnread")}</span>
            </div>
          )}
          {!loadFailed && rules.length === 0 && (
            <EmptyState
              className="m-3"
              icon={Bell}
              title={t("auto.noRulesTitle")}
              body={t("auto.noRulesBody")}
              action={{ label: t("auto.newRuleButton"), onClick: onNew }}
            />
          )}
          {!loadFailed && rules.length > 0 && (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t("auto.rule")}</TableHead>
                  <TableHead>{t("auto.endpoint")}</TableHead>
                  <TableHead>{t("auto.subscribedTo")}</TableHead>
                  <TableHead className="text-center">{t("i18nSweep.on")}</TableHead>
                  <TableHead className="w-28" />
                </TableRow>
              </TableHeader>
              <TableBody>
                {rules.map((r) => (
                  <TableRow key={r.id}>
                    <TableCell>
                      <div className="text-sm">{r.name}</div>
                      <div className="text-sm text-muted-foreground">
                        {t("auto.ruleSummary", {
                          format: formatLabel(t, r.format),
                          severity: severityLabel(t, r.minSeverity),
                          debounce: r.debounceSeconds,
                          interval: r.minIntervalSeconds,
                        })}
                      </div>
                    </TableCell>
                    {/* The stored URL is never sent back; this is the mask, and
                        editing it is how you replace the endpoint. */}
                    <TableCell className="max-w-56 truncate font-mono text-sm text-muted-foreground">
                      {r.url}
                    </TableCell>
                    <TableCell>
                      {(r.events ?? []).length === 0 ? (
                        <Badge variant="outline">{t("hooks.allTriggers")}</Badge>
                      ) : (
                        <span className="text-sm text-muted-foreground">
                          {(r.events ?? []).length === 1
                            ? t("auto.eventCountOne", { count: 1 })
                            : t("auto.eventCountMany", { count: (r.events ?? []).length })}
                        </span>
                      )}
                    </TableCell>
                    <TableCell className="text-center">
                      <Switch
                        checked={r.enabled}
                        onCheckedChange={(v) => toggle(r, v)}
                        aria-label={t("hooks.enableAria", { name: r.name })}
                      />
                    </TableCell>
                    <TableCell>
                      <div className="flex justify-end gap-0.5">
                        <Button
                          variant="ghost"
                          size="icon-sm"
                          onClick={() => test(r)}
                          disabled={testing === r.id}
                          aria-label={t("auto.sendTest")}
                          title={t("auto.sendTestTitle")}
                        >
                          {testing === r.id ? <Loader2 className="animate-spin" /> : <Send />}
                        </Button>
                        <Button
                          variant="ghost"
                          size="icon-sm"
                          onClick={() => onEdit(r)}
                          aria-label={t("auto.edit")}
                        >
                          <Pencil />
                        </Button>
                        <Button
                          variant="ghost"
                          size="icon-sm"
                          onClick={() => confirmDelete.ask(r)}
                          aria-label={t("auto.delete")}
                          className="text-muted-foreground hover:text-down"
                        >
                          <Trash2 />
                        </Button>
                      </div>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>{t("auto.delivery")}</CardTitle>
        </CardHeader>
        <CardContent className="grid grid-cols-2 gap-2">
          {/* Six calm zeros over an unread meta call say "nothing has been
              delivered and nothing has failed", which is the one reading an
              operator checking on their alerting must not be given. */}
          {loadFailed && !stats && (
            <p className="col-span-2 flex items-start gap-1.5 rounded border border-warn/50 bg-warn/5 p-2 text-sm text-warn">
              <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" />
              {t("auto.deliveryUnread")}
            </p>
          )}
          <Stat labelKey="auto.sent" value={stats?.sent ?? 0} />
          <Stat labelKey="auto.failed" value={stats?.failed ?? 0} tone={stats?.failed ? "down" : "muted"} />
          <Stat labelKey="auto.coalesced" value={stats?.coalesced ?? 0} tone="muted" />
          <Stat labelKey="auto.pending" value={stats?.pending ?? 0} tone="muted" />
          <Stat
            labelKey="auto.dropped"
            value={stats?.dropped ?? 0}
            tone={stats?.dropped ? "warn" : "muted"}
          />
          <Stat labelKey="auto.retries" value={stats?.retries ?? 0} tone="muted" />
          {/* app-council A58: the four quieter counters, said once in words. */}
          <p className="col-span-2 text-sm text-muted-foreground">{t("auto.deliveryStatsHint")}</p>
          {stats?.lastSent && (
            <Stat
              className="col-span-2"
              labelKey="auto.lastDelivery"
              value={timestamp(stats.lastSent)}
              tone="muted"
            />
          )}
          {stats?.lastError && (
            <p className="col-span-2 flex items-start gap-1.5 rounded border border-down/50 bg-down/5 p-2 text-sm text-down">
              <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" />
              {stats.lastError}
            </p>
          )}
        </CardContent>
      </Card>
      <ConfirmDestructive
        open={confirmDelete.open}
        onOpenChange={confirmDelete.onOpenChange}
        subject={confirmDelete.target?.name ?? ""}
        title={t("auto.deleteRuleTitle")}
        description={t("auto.deleteRuleDesc")}
        confirmLabel={t("auto.deleteRule")}
        onConfirm={async () => {
          if (confirmDelete.target) await remove(confirmDelete.target);
        }}
      />
    </div>
  );
}

function RuleDialog({
  draft,
  meta,
  onClose,
  onSaved,
}: Readonly<{
  draft: AlertRule;
  meta: AlertsMeta;
  onClose: () => void;
  onSaved: () => void;
}>) {
  const t = useT();
  const [form, setForm] = useState<AlertRule>(draft);
  const [saving, setSaving] = useState(false);
  const editing = draft.id > 0;
  const events = form.events ?? [];
  // app-council A55: "every event" is a switch, on by default, rather than
  // what an empty checkbox list happens to mean. The server's wire shape is
  // unchanged -- an empty list is still every event -- so this is the one
  // place the two readings are told apart.
  const [allEvents, setAllEvents] = useState(() => events.length === 0);
  const eventsBlocked = !allEvents && events.length === 0;

  const toggleEvent = (t: string) =>
    setForm((f) => {
      const cur = f.events ?? [];
      return { ...f, events: cur.includes(t) ? cur.filter((x) => x !== t) : [...cur, t] };
    });

  const save = async () => {
    setSaving(true);
    try {
      const body = {
        name: form.name,
        // Left as the mask when the operator did not touch it; the server
        // reads that as "keep the endpoint you already have".
        url: form.url,
        format: form.format,
        events: allEvents ? [] : events,
        minSeverity: form.minSeverity,
        debounceSeconds: form.debounceSeconds,
        minIntervalSeconds: form.minIntervalSeconds,
        enabled: form.enabled,
        // Sent on every save, create and edit alike. Omitting it on the edit
        // path would make the box un-tickable for a rule that already exists,
        // which is precisely the rule an operator is fixing when they hit the
        // refusal.
        allowPrivateTarget: Boolean(form.allowPrivateTarget),
      };
      if (editing) await http.put(`/alerts/rules/${form.id}`, body);
      else await http.post("/alerts/rules", body);
      toast.success(editing ? t("auto.ruleSaved") : t("auto.ruleCreated"));
      onSaved();
    } catch (err) {
      toast.error(errText(err, t("auto.couldNotSaveTheRule")));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{editing ? t("auto.editRule") : t("auto.newRule")}</DialogTitle>
          <DialogDescription>
            {t("auto.ruleDialogDesc")}
          </DialogDescription>
        </DialogHeader>

        <div className="flex max-h-[60vh] flex-col gap-3 overflow-y-auto pr-1">
          <div className="flex flex-col gap-1">
            <Label htmlFor="rule-name">{t("auto.name")}</Label>
            <Input
              id="rule-name"
              value={form.name}
              maxLength={meta.bounds.maxNameLen || 120}
              placeholder={t("auto.rulePlaceholder")}
              onChange={(e) => setForm({ ...form, name: e.target.value })}
            />
          </div>

          <div className="flex flex-col gap-1">
            <Label htmlFor="rule-url">{t("auto.webhookUrl")}</Label>
            <Input
              id="rule-url"
              value={form.url}
              spellCheck={false}
              placeholder={t("auto.webhookPlaceholder")}
              onChange={(e) => setForm({ ...form, url: e.target.value })}
            />
            <span className="text-sm text-muted-foreground">
              {editing
                ? t("auto.secretMasked") : t("auto.webhookHint")}
            </span>
          </div>

          {/* THE OPT-IN THE SERVER'S REFUSAL ASKS FOR. #771.
              alerts.Rule.Validate rejects a private address with "set
              allowPrivateTarget to permit a self-hosted endpoint on purpose",
              and nothing on this dialog could set it -- so an operator pointing
              an alert at their own Home Assistant or ntfy box on the same LAN,
              which is the ordinary case for a self-hosted install, met a 400
              naming a field that existed only in the API.

              Worded as a fact rather than a warning. The risk is real and
              specific -- an unchecked URL here reaches the cloud metadata
              service and reports whether a port answered, which is a port
              scanner driven from a form -- but a scary sentence over a normal
              workflow is one an operator learns to click past. */}
          <label className="flex items-start gap-2">
            <Checkbox
              className="mt-0.5"
              checked={Boolean(form.allowPrivateTarget)}
              onCheckedChange={(v) => setForm({ ...form, allowPrivateTarget: Boolean(v) })}
              aria-label={t("common.allowPrivateTarget")}
            />
            <span className="flex flex-col gap-0.5">
              <span className="text-sm">{t("common.allowPrivateTarget")}</span>
              <span className="text-sm text-muted-foreground">
                {t("common.allowPrivateTargetHint")}
              </span>
            </span>
          </label>

          <div className="grid grid-cols-2 gap-3">
            {/* app-council A58: every SelectTrigger is named by its Label
                through id/htmlFor, so a screen reader announces more than
                the current value. */}
            <div className="flex flex-col gap-1">
              <Label htmlFor="rule-format">{t("auto.payloadFormat")}</Label>
              <Select
                value={form.format}
                onValueChange={(v) => setForm({ ...form, format: v as AlertFormat })}
              >
                <SelectTrigger id="rule-format">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {meta.formats.map((f) => (
                    <SelectItem key={f} value={f}>
                      {formatLabel(t, f)}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="flex flex-col gap-1">
              <Label htmlFor="rule-severity">{t("auto.minSeverity")}</Label>
              <Select
                value={form.minSeverity}
                onValueChange={(v) => setForm({ ...form, minSeverity: v as AlertSeverity })}
              >
                <SelectTrigger id="rule-severity">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {meta.severities.map((sv) => (
                    <SelectItem key={sv} value={sv}>
                      {severityLabel(t, sv)}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          </div>

          <fieldset className="flex flex-col gap-1.5">
            <legend className="mb-1 text-sm font-medium">{t("auto.events")}</legend>
            <label className="flex items-start gap-2">
              <Switch
                className="mt-0.5"
                checked={allEvents}
                onCheckedChange={setAllEvents}
                aria-label={t("auto.allEvents")}
              />
              <span className="flex flex-col gap-0.5">
                <span className="text-sm">{t("auto.allEvents")}</span>
                <span className="text-sm text-muted-foreground">{t("auto.allEventsHint")}</span>
              </span>
            </label>
            {!allEvents && (
              <div className="grid gap-1.5 sm:grid-cols-2">
                {meta.events.map((ev) => (
                  <label key={ev} className="flex items-center gap-2 text-sm">
                    <Checkbox checked={events.includes(ev)} onCheckedChange={() => toggleEvent(ev)} />
                    {eventLabel(t, ev)}
                  </label>
                ))}
              </div>
            )}
          </fieldset>

          <div className="grid grid-cols-2 gap-3">
            <div className="flex flex-col gap-1">
              <Label htmlFor="rule-debounce">{t("auto.coalescingWindow")}</Label>
              <Input
                id="rule-debounce"
                type="number"
                min={meta.bounds.minDebounceSeconds || 1}
                max={meta.bounds.maxDebounceSeconds || 3600}
                value={form.debounceSeconds}
                aria-describedby="rule-debounce-hint"
                onChange={(e) => setForm({ ...form, debounceSeconds: Number(e.target.value) })}
              />
              <span id="rule-debounce-hint" className="text-sm text-muted-foreground">
                {t("auto.coalescingHint")}
              </span>
            </div>
            <div className="flex flex-col gap-1">
              <Label htmlFor="rule-interval">{t("auto.minGap")}</Label>
              <Input
                id="rule-interval"
                type="number"
                min={meta.bounds.minIntervalSeconds || 1}
                max={meta.bounds.maxIntervalSeconds || 86400}
                value={form.minIntervalSeconds}
                onChange={(e) => setForm({ ...form, minIntervalSeconds: Number(e.target.value) })}
              />
            </div>
          </div>
        </div>

        <DialogFooter className="flex-col items-stretch gap-2 sm:flex-row sm:items-center">
          <DisabledReason
            id="rule-save-reason"
            className="mr-auto"
            reason={eventsBlocked ? t("auto.blockEventsNone") : null}
          />
          <Button variant="ghost" size="sm" onClick={onClose}>
            {t("common.cancel")}
          </Button>
          <Button
            size="sm"
            onClick={save}
            disabled={saving || !form.name.trim() || eventsBlocked}
            aria-describedby={eventsBlocked ? "rule-save-reason" : undefined}
          >
            {saving && <Loader2 className="animate-spin" />}
            {editing ? t("auto.saveRule") : t("auto.createRule")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/* ------------------------------------------------------------ schedules */

function Schedules({
  schedules,
  runs,
  loadFailed,
  onReload,
  onEdit,
  onNew,
}: Readonly<{
  schedules: Schedule[];
  runs: ScheduleRun[];
  loadFailed: boolean;
  onReload: () => void;
  onEdit: (s: Schedule) => void;
  onNew: () => void;
}>) {
  const t = useT();
  const { status } = useLiveData();
  const destNames = useMemo(() => {
    const m = new Map<number, string>();
    for (const d of status?.destinations ?? []) m.set(d.id, d.name);
    return m;
  }, [status]);

  const toggle = async (s: Schedule, enabled: boolean) => {
    try {
      const res = await http.put<{ warnings?: string[] }>(`/schedules/${s.id}`, {
        name: s.name,
        enabled,
        action: s.action,
        kind: s.kind,
        destinationIds: s.destinationIds ?? [],
        // Sent as it is stored, so the on/off switch cannot change what the
        // schedule acts on (A54).
        allDestinations: Boolean(s.allDestinations),
        tz: s.tz,
        atMinutes: s.atMinutes,
        days: s.days ?? [],
        runAt: s.runAt,
        graceSeconds: s.graceSeconds,
      });
      // Switching a schedule off withdraws the events it pre-announced; one
      // that cannot be withdrawn from here is named.
      sayScheduleWarnings(res);
      onReload();
    } catch (err) {
      toast.error(errText(err, t("auto.couldNotChangeTheSchedule")));
    }
  };

  const confirmDelete = useConfirm<Schedule>();

  const remove = async (s: Schedule) => {
    try {
      const res = await http.del<{ status: string; warnings?: string[] }>(`/schedules/${s.id}`);
      toast.success(t("auto.scheduleDeleted"));
      // What the delete could not withdraw -- a Facebook event page, which
      // has no cancel call -- in the server's words.
      sayScheduleWarnings(res);
      onReload();
    } catch (err) {
      toast.error(errText(err, t("auto.couldNotDeleteTheSchedule")));
    }
  };

  const targets = (s: Schedule) => {
    // A playlist schedule carries NO destinations, by design: the server
    // refuses one that names any, and the dialog clears them. Falling through
    // to the destination wording below would then print "every destination"
    // under every playlist row -- telling the operator this schedule does the
    // one thing its validation exists to forbid.
    if (isPlaylistAction(s.action)) return t("auto.targetPlaylist");
    // The flag, not an empty list, is "every destination" (A54). A row with
    // neither does not run, and says so instead of claiming everything.
    if (s.allDestinations) return t("auto.targetEveryDestination");
    const ids = s.destinationIds ?? [];
    if (ids.length === 0) return t("auto.targetNoDestinations");
    return ids.map((id) => destNames.get(id) ?? `#${id}`).join(", ");
  };

  return (
    <div className="grid gap-3 lg:grid-cols-[minmax(0,1fr)_18rem]">
      <Card>
        <CardHeader className="flex-row items-center justify-between">
          <CardTitle>{t("auto.schedules")}</CardTitle>
          <Button size="sm" onClick={onNew}>
            <Plus /> {t("auto.newSchedule")}
          </Button>
        </CardHeader>
        <CardContent className="px-0 pb-0">
          {loadFailed && (
            <div className="flex items-start gap-1.5 px-3 py-8 text-sm text-warn">
              <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" />
              <span className="text-left">{t("auto.schedulesUnread")}</span>
            </div>
          )}
          {!loadFailed && schedules.length === 0 && (
            <EmptyState
              className="m-3"
              icon={CalendarClock}
              title={t("auto.noSchedulesTitle")}
              body={t("auto.noSchedulesBody")}
              action={{ label: t("auto.newSchedule"), onClick: onNew }}
            />
          )}
          {!loadFailed && schedules.length > 0 && (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t("auto.schedule")}</TableHead>
                  <TableHead>{t("auto.when")}</TableHead>
                  <TableHead>{t("auto.next")}</TableHead>
                  <TableHead className="text-center">{t("i18nSweep.on")}</TableHead>
                  <TableHead className="w-20" />
                </TableRow>
              </TableHeader>
              <TableBody>
                {schedules.map((s) => (
                  <TableRow key={s.id}>
                    <TableCell>
                      <div className="flex items-center gap-1.5 text-sm">
                        {/* app-council A57: the translated action, not its id. */}
                        <Badge variant={isStartAction(s.action) ? "live" : "outline"}>
                          {scheduleActionLabel(s.action, t)}
                        </Badge>
                        {s.name}
                      </div>
                      <div className="truncate text-sm text-muted-foreground">
                        {targets(s)}
                      </div>
                    </TableCell>
                    <TableCell className="text-sm text-muted-foreground">
                      {describeSchedule(t, s)}
                    </TableCell>
                    <TableCell className="tnum font-mono text-sm">
                      {s.nextAt ? (
                        timestamp(s.nextAt)
                      ) : (
                        <span className="text-muted-foreground">{t("auto.neverAgain")}</span>
                      )}
                    </TableCell>
                    <TableCell className="text-center">
                      <Switch
                        checked={s.enabled}
                        onCheckedChange={(v) => toggle(s, v)}
                        aria-label={t("hooks.enableAria", { name: s.name })}
                      />
                    </TableCell>
                    <TableCell>
                      <div className="flex justify-end gap-0.5">
                        <Button
                          variant="ghost"
                          size="icon-sm"
                          onClick={() => onEdit(s)}
                          aria-label={t("auto.edit")}
                        >
                          <Pencil />
                        </Button>
                        <Button
                          variant="ghost"
                          size="icon-sm"
                          onClick={() => confirmDelete.ask(s)}
                          aria-label={t("auto.delete")}
                          className="text-muted-foreground hover:text-down"
                        >
                          <Trash2 />
                        </Button>
                      </div>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>{t("auto.lastSweep")}</CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-2">
          {runs.length === 0 ? (
            <EmptyState title={t("auto.noRunsTitle")} body={t("auto.noRunsBody")} />
          ) : (
            runs.map((r) => (
              <div key={`${r.id}-${r.at}`} className="flex flex-col gap-0.5 border-b border-border pb-2 last:border-0">
                <div className="flex items-center justify-between gap-2">
                  <span className="truncate text-sm">{r.name}</span>
                  <Badge variant={runOutcomeVariant(r)}>
                    {runOutcomeLabel(t, r)}
                  </Badge>
                </div>
                <span className="tnum font-mono text-sm text-muted-foreground">
                  {timestamp(r.at)}
                </span>
                <span className="text-sm text-muted-foreground">{r.error ?? r.reason}</span>
              </div>
            ))
          )}
          <p className="text-sm text-muted-foreground">
            {t("auto.missedNote")}
          </p>
        </CardContent>
      </Card>
      <RecurringCalendar />
      <ConfirmDestructive
        open={confirmDelete.open}
        onOpenChange={confirmDelete.onOpenChange}
        subject={confirmDelete.target?.name ?? ""}
        title={t("auto.deleteScheduleTitle")}
        description={t("auto.deleteScheduleDesc")}
        confirmLabel={t("auto.deleteSchedule")}
        onConfirm={async () => {
          if (confirmDelete.target) await remove(confirmDelete.target);
        }}
      />
    </div>
  );
}

function ScheduleDialog({
  draft,
  onClose,
  onSaved,
}: Readonly<{
  draft: Schedule;
  onClose: () => void;
  onSaved: () => void;
}>) {
  const t = useT();
  const { status } = useLiveData();
  const [form, setForm] = useState<Schedule>(draft);
  const [saving, setSaving] = useState(false);
  const editing = draft.id > 0;
  const days = form.days ?? [];
  const dests = form.destinationIds ?? [];
  const allDests = Boolean(form.allDestinations);

  // Whether the live snapshot has arrived at all. `status === null` is NOT the
  // same fact as "this install has no destinations", and the two used to
  // render identically: an empty checkbox list under a paragraph promising
  // that none selected means every destination.
  const destinationsKnown = status !== null;
  const blocked = scheduleBlock(form, { destinationsKnown, editing, now: Date.now() });
  const nameReasonId = useId();

  const toggleDay = (d: number) =>
    setForm((f) => {
      const cur = f.days ?? [];
      return { ...f, days: cur.includes(d) ? cur.filter((x) => x !== d) : [...cur, d] };
    });

  const toggleDest = (id: number) =>
    setForm((f) => {
      const cur = f.destinationIds ?? [];
      return {
        ...f,
        destinationIds: cur.includes(id) ? cur.filter((x) => x !== id) : [...cur, id],
      };
    });

  const save = async () => {
    setSaving(true);
    try {
      const body = {
        name: form.name,
        enabled: form.enabled,
        action: form.action,
        kind: form.kind,
        // Never both: the server refuses a list beside allDestinations.
        destinationIds: allDests ? [] : dests,
        allDestinations: allDests,
        tz: form.tz,
        atMinutes: form.atMinutes,
        days,
        // The wire field is a Go time.Time and cannot take "", so the empty
        // marker becomes the zero instant here -- reachable only for a daily
        // or weekly schedule, where the server ignores it. `blocked` refuses
        // to let a one-shot get this far unset.
        runAt: form.runAt || new Date(0).toISOString(),
        graceSeconds: form.graceSeconds,
      };
      const res = editing
        ? await http.put<{ warnings?: string[] }>(`/schedules/${form.id}`, body)
        : await http.post<{ warnings?: string[] }>("/schedules", body);
      toast.success(editing ? t("auto.scheduleSaved") : t("auto.scheduleCreated"));
      sayScheduleWarnings(res);
      onSaved();
    } catch (err) {
      toast.error(errText(err, t("auto.couldNotSaveTheSchedule")));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{editing ? t("auto.editSchedule") : t("auto.newSchedule")}</DialogTitle>
          <DialogDescription>
            {t("auto.scheduleDialogDesc")}
          </DialogDescription>
        </DialogHeader>

        <div className="flex max-h-[60vh] flex-col gap-3 overflow-y-auto pr-1">
          <div className="flex flex-col gap-1">
            <Label htmlFor="sch-name">{t("auto.name")}</Label>
            <Input
              id="sch-name"
              value={form.name}
              placeholder={t("auto.schedulePlaceholder")}
              onChange={(e) => setForm({ ...form, name: e.target.value })}
            />
          </div>

          <div className="grid grid-cols-2 gap-3">
            <div className="flex flex-col gap-1">
              <Label htmlFor="sch-action">{t("auto.action")}</Label>
              <Select
                value={form.action}
                // What the switch does to the destination choice lives in
                // formForAction (A54): a playlist clears both, and an All
                // ticked for a start does not carry into a stop.
                onValueChange={(v) => setForm({ ...form, ...formForAction(form, v as ScheduleAction) })}
              >
                <SelectTrigger id="sch-action">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {SCHEDULE_ACTIONS.map((a) => (
                    <SelectItem key={a} value={a}>
                      {scheduleActionLabel(a, t)}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="flex flex-col gap-1">
              <Label htmlFor="sch-kind">{t("auto.repeats")}</Label>
              <Select
                value={form.kind}
                onValueChange={(v) => setForm({ ...form, kind: v as ScheduleKind })}
              >
                <SelectTrigger id="sch-kind">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="once">{t("auto.once")}</SelectItem>
                  <SelectItem value="daily">{t("auto.everyDay")}</SelectItem>
                  <SelectItem value="weekly">{t("auto.chosenWeekdays")}</SelectItem>
                </SelectContent>
              </Select>
            </div>
          </div>

          {form.kind === "once" ? (
            <div className="flex flex-col gap-1">
              <Label htmlFor="sch-runat">{t("auto.firesAt")}</Label>
              <Input
                id="sch-runat"
                type="datetime-local"
                value={toLocalInput(form.runAt)}
                onChange={(e) => setForm({ ...form, runAt: fromLocalInput(e.target.value) })}
              />
              <span className="text-sm text-muted-foreground">
                {t("auto.runAtHint")}
              </span>
            </div>
          ) : (
            <>
              <div className="grid grid-cols-2 gap-3">
                <div className="flex flex-col gap-1">
                  <Label htmlFor="sch-time">{t("auto.time")}</Label>
                  <Input
                    id="sch-time"
                    type="time"
                    value={hhmm(form.atMinutes)}
                    onChange={(e) =>
                      setForm({ ...form, atMinutes: minutesOf(e.target.value) })
                    }
                  />
                </div>
                <div className="flex flex-col gap-1">
                  <Label htmlFor="sch-tz">{t("auto.timeZone")}</Label>
                  <Input
                    id="sch-tz"
                    list="sch-tz-options"
                    value={form.tz}
                    spellCheck={false}
                    placeholder={t("auto.tzPlaceholder")}
                    onChange={(e) => setForm({ ...form, tz: e.target.value })}
                  />
                  <datalist id="sch-tz-options">
                    <option value="UTC" />
                    <option value={browserZone()} />
                  </datalist>
                  <span className="text-sm text-muted-foreground">
                    {t("auto.tzHint")}
                  </span>
                </div>
              </div>

              {form.kind === "weekly" && (
                <div className="flex flex-col gap-1.5">
                  <Label>{t("auto.days")}</Label>
                  <div className="flex flex-wrap gap-3">
                    {WEEKDAY_KEYS.map((label, i) => (
                      <label key={label} className="flex items-center gap-1.5 text-sm">
                        <Checkbox checked={days.includes(i)} onCheckedChange={() => toggleDay(i)} />
                        {t(label)}
                      </label>
                    ))}
                  </div>
                </div>
              )}
            </>
          )}

          {!isPlaylistAction(form.action) && (
            <fieldset className="flex flex-col gap-1.5">
              <legend className="mb-1 text-sm font-medium">{t("auto.destinations")}</legend>
              {/* app-council A54: the hint says what THIS action does to the
                  destinations it acts on. It used to say "none selected means
                  every destination, which is what start the show usually
                  means" under a stop as well. */}
              <p className="text-sm text-muted-foreground">
                {form.action === "stop" ? t("auto.destinationsStopHint") : t("auto.destinationsStartHint")}
              </p>
              {/* The explicit choice. Every destination is something ticked,
                  never what an untouched list means. */}
              <label className="flex items-start gap-2">
                <Checkbox
                  className="mt-0.5"
                  checked={allDests}
                  onCheckedChange={(v) => setForm({ ...form, allDestinations: Boolean(v) })}
                  aria-label={t("auto.allDestinations")}
                />
                <span className="flex flex-col gap-0.5">
                  <span className="text-sm">{t("auto.allDestinations")}</span>
                  <span className="text-sm text-muted-foreground">{t("auto.allDestinationsHint")}</span>
                </span>
              </label>
              {!allDests && destinationsKnown && (
                <div className="grid gap-1.5 sm:grid-cols-2">
                  {status.destinations.map((d) => (
                    <label key={d.id} className="flex items-center gap-2 text-sm">
                      <Checkbox
                        checked={dests.includes(d.id)}
                        onCheckedChange={() => toggleDest(d.id)}
                      />
                      <span className="truncate">{d.name}</span>
                    </label>
                  ))}
                </div>
              )}
              {!allDests && !destinationsKnown && (
                // An empty list is a positive claim -- "this install has no
                // destinations" -- so it is not drawn before the list arrives.
                <span className="text-sm text-warn">
                  {t("auto.blockDestinationsUnknown")}
                </span>
              )}
            </fieldset>
          )}

          <div className="flex flex-col gap-1">
            <Label htmlFor="sch-grace">{t("auto.latenessAllowance")}</Label>
            <Input
              id="sch-grace"
              type="number"
              min={30}
              max={86400}
              value={form.graceSeconds}
              aria-describedby="sch-grace-hint"
              onChange={(e) => setForm({ ...form, graceSeconds: Number(e.target.value) })}
            />
            <span id="sch-grace-hint" className="text-sm text-muted-foreground">
              {t("auto.graceHint")}
            </span>
          </div>
        </div>

        {editing && form.action === "start" ? <BroadcastTemplateEditor scheduleId={form.id} /> : null}
        <DialogFooter className="flex-col items-stretch gap-2 sm:flex-row sm:items-center">
          {/* The reason BESIDE the button, not in a title attribute on it:
              button.tsx sets `disabled:pointer-events-none`, so a title on a
              disabled button is unreachable by mouse and by keyboard. */}
          {/* An empty name is not a problem to warn about, only the next
              thing to do, so it is the kit's quiet DisabledReason (linked to
              the button) rather than the amber line the other blocks use. */}
          {blocked.kind === "name" && (
            <DisabledReason id={nameReasonId} className="mr-auto" reason={t(blocked.reason)} />
          )}
          {blocked.kind !== "ok" && blocked.kind !== "name" && (
            <span className="mr-auto text-left text-sm text-warn">{t(blocked.reason)}</span>
          )}
          <Button variant="ghost" size="sm" onClick={onClose}>
            {t("common.cancel")}
          </Button>
          <Button
            size="sm"
            onClick={save}
            disabled={saving || blocked.kind !== "ok"}
            aria-describedby={blocked.kind === "name" ? nameReasonId : undefined}
          >
            {saving && <Loader2 className="animate-spin" />}
            {editing ? t("auto.saveSchedule") : t("auto.createSchedule")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
