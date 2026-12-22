import { useState } from "react";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import {
  alertPref,
  notificationsSupported,
  playAlertSound,
  setAlertPref,
} from "@/lib/failureAlerts";
import { useT } from "@/lib/i18n";

/** The two opt-in signals for a failed destination. Kept in this browser, not
 *  in the server settings: a sound belongs to the machine someone sits at. */
export function BrowserAlertsCard() {
  const t = useT();
  const supported = notificationsSupported();
  const [sound, setSound] = useState(() => alertPref("sound"));
  const [notify, setNotify] = useState(
    () => alertPref("notify") && supported && Notification.permission === "granted",
  );
  const [blocked, setBlocked] = useState(false);

  const changeSound = (on: boolean) => {
    setAlertPref("sound", on);
    setSound(on);
    // Plays once so the operator hears what they chose.
    if (on) playAlertSound();
  };

  // Permission is asked here and nowhere else: only on the operator's click.
  const changeNotify = async (on: boolean) => {
    const granted = on && (await Notification.requestPermission()) === "granted";
    setBlocked(on && !granted);
    setAlertPref("notify", granted);
    setNotify(granted);
  };

  return (
    <Card>
      <CardHeader>
        <CardTitle>{t("failAlert.cardTitle")}</CardTitle>
      </CardHeader>
      <CardContent className="flex flex-col gap-2">
        <p className="text-sm text-muted-foreground">{t("failAlert.cardBody")}</p>
        <div className="flex items-center gap-2">
          <Switch id="alert-sound" checked={sound} onCheckedChange={changeSound} />
          <Label htmlFor="alert-sound">{t("failAlert.sound")}</Label>
        </div>
        <div className="flex items-center gap-2">
          <Switch
            id="alert-notify"
            checked={notify}
            disabled={!supported}
            onCheckedChange={(on) => void changeNotify(on)}
          />
          <Label htmlFor="alert-notify">{t("failAlert.notify")}</Label>
        </div>
        {!supported && <p className="text-sm text-warn">{t("failAlert.unsupported")}</p>}
        {blocked && <p className="text-sm text-warn">{t("failAlert.blocked")}</p>}
      </CardContent>
    </Card>
  );
}
