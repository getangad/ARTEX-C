"use client";

import * as React from "react";

import { type Query, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { ExternalLinkIcon, Loader2Icon, LogInIcon, LogOutIcon } from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { t } from "@/i18n";
import { api } from "@/lib/api";
import { refreshQueries, writeQueryData } from "@/lib/query/client";
import { queryKeys } from "@/lib/query/keys";
import type { ClaudeCodeInfo } from "@/lib/types";

const active = (info?: ClaudeCodeInfo) => info?.login.state === "starting" || info?.login.state === "waiting";

// watching keeps the polls going when one of them could not reach the sign-in service.
export function useClaudeCode(enabled: boolean, watching = false) {
  return useQuery({
    queryKey: queryKeys.claudeCode(),
    queryFn: api.claudeCode,
    enabled,
    refetchInterval: (q: Query<ClaudeCodeInfo>) => (watching || active(q.state.data) ? 1500 : false),
    // The sign-in tab hides this one, and only these polls send it to the sign-in page.
    refetchIntervalInBackground: true,
    refetchOnWindowFocus: true,
  });
}

function stateText(info: ClaudeCodeInfo) {
  const { state, reason, email, subscription_type: plan } = info.status;
  if (state === "signed_in") {
    const who = email ? t("Signed in as {email}", { email }) : t("Signed in");
    return plan ? `${who} · ${plan}` : who;
  }
  if (state === "signed_out") return t("Not signed in");
  if (reason === "no_binary") return t("The claude program is not installed on this server.");
  return t("The Claude login could not be checked.");
}

export function ClaudeCodeLoginCard({ open }: { open: boolean }) {
  const queryClient = useQueryClient();
  // The sign-in started here, until it is seen to end.
  const [watched, setWatched] = React.useState<string>();
  const query = useClaudeCode(open, !!watched);
  const info = query.data;
  const login = info?.login;
  const refresh = () => refreshQueries(queryClient, { queryKey: queryKeys.claudeCode() });

  // Browsers block a tab opened after a wait, so the click opens it empty and
  // the sign-in URL follows once claude reports it.
  const tab = React.useRef<Window | null>(null);
  React.useEffect(() => {
    if (!watched || !login || info?.login_error) return;
    if (login.id !== watched) {
      // Another sign-in took its place, or the service restarted.
      setWatched(undefined);
      tab.current?.close();
      tab.current = null;
      return;
    }
    if (login.state === "waiting" && login.url?.startsWith("https://")) {
      if (tab.current && !tab.current.closed) tab.current.location.href = login.url;
      tab.current = null;
      return;
    }
    if (login.state === "starting" || login.state === "waiting") return;
    setWatched(undefined);
    tab.current?.close();
    tab.current = null;
    if (login.state === "succeeded") toast.success(t("Signed in to Claude"));
    else if (login.state === "failed") toast.error(t("Sign-in failed: {error}", { error: login.error ?? "" }));
  }, [login, info?.login_error, watched]);

  const start = useMutation({
    mutationFn: api.startClaudeCodeLogin,
    onMutate: () => {
      tab.current = window.open("about:blank", "_blank");
      if (tab.current) tab.current.opener = null;
    },
    onSuccess: async (started) => {
      await writeQueryData<ClaudeCodeInfo>(
        queryClient,
        queryKeys.claudeCode(),
        (old) => old && { ...old, login: started, login_error: undefined },
      );
      setWatched(started.id);
    },
    onError: (e) => {
      tab.current?.close();
      tab.current = null;
      toast.error(t("Sign-in failed: {error}", { error: e.message }));
    },
  });
  const cancel = useMutation({
    mutationFn: api.cancelClaudeCodeLogin,
    onSettled: () => void refresh(),
    onError: (e) => toast.error(e.message),
  });
  const signOut = useMutation({
    mutationFn: api.logoutClaudeCode,
    onSuccess: () => toast.success(t("Signed out of Claude")),
    onSettled: () => void refresh(),
    onError: (e) => toast.error(e.message),
  });

  const signedIn = info?.status.state === "signed_in";
  const pending = !!watched || active(info);
  const pendingId = login?.id ?? watched;
  return (
    <section className="grid gap-2 rounded-lg border p-3" aria-label={t("Claude Code login")} aria-live="polite">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="min-w-0">
          <h3 className="font-medium text-sm">{t("Claude Code login")}</h3>
          <p className="break-words text-muted-foreground text-xs">
            {info ? stateText(info) : query.isError ? query.error.message : t("Checking login state…")}
          </p>
        </div>
        {pending && pendingId ? (
          <Button
            type="button"
            size="sm"
            variant="outline"
            disabled={cancel.isPending}
            onClick={() => cancel.mutate(pendingId)}
          >
            {t("Cancel")}
          </Button>
        ) : signedIn ? (
          <Button
            type="button"
            size="sm"
            variant="outline"
            disabled={signOut.isPending}
            onClick={() => signOut.mutate()}
          >
            {signOut.isPending ? <Loader2Icon className="animate-spin" /> : <LogOutIcon />}
            {t("Sign out")}
          </Button>
        ) : (
          <Button
            type="button"
            size="sm"
            disabled={!info || !!info.login_error || info.status.reason === "no_binary" || start.isPending}
            onClick={() => start.mutate()}
          >
            {start.isPending ? <Loader2Icon className="animate-spin" /> : <LogInIcon />}
            {t("Sign in with Claude")}
          </Button>
        )}
      </div>
      {pending && (
        <div className="grid gap-1 text-xs">
          <p className="flex items-center gap-2">
            <Loader2Icon className="size-3 animate-spin" />
            {t("Waiting for you to finish signing in…")}
            {login?.url?.startsWith("https://") && (
              <a
                href={login.url}
                target="_blank"
                rel="noopener noreferrer"
                className="inline-flex items-center gap-1 underline"
              >
                {t("Open the sign-in page")}
                <ExternalLinkIcon className="size-3" />
              </a>
            )}
          </p>
          <p className="text-muted-foreground">
            {t("Use a browser on the machine that runs ARTEX: the sign-in page returns to localhost there.")}
          </p>
        </div>
      )}
      {!signedIn && info?.login_error && <p className="break-words text-destructive text-xs">{info.login_error}</p>}
      {!pending && login?.state === "failed" && !signedIn && (
        <p className="break-words text-destructive text-xs">{login.error}</p>
      )}
      <p className="text-muted-foreground text-xs">
        {t(
          "The official claude program signs in and keeps the token; ARTEX never sees it. For the owner of this Claude account only: usage counts toward your plan, and everyone who can use this ARTEX runs on it.",
        )}
      </p>
    </section>
  );
}
