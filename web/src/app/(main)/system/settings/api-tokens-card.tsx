"use client";

import * as React from "react";

import { CheckIcon, CopyIcon, KeyRoundIcon, PlusIcon, Trash2Icon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { t } from "@/i18n";
import { api } from "@/lib/api";
import type { APIToken, APITokenScope } from "@/lib/types";

// Mirrors db.APITokenScopes on the server. A token can only call the routes its
// scopes name; anything else answers 403 before a handler runs.
const SCOPE_LABELS: Record<APITokenScope, string> = {
  "tasks:create": t("Create tasks"),
  "tasks:read": t("Read a task and its goals"),
  "tasks:scope": t("Declare a task's target host"),
  "tasks:control": t("Pause or resume a task"),
  "traffic:read": t("Read recorded exchanges (evidence)"),
};

const ALL_SCOPES = Object.keys(SCOPE_LABELS) as APITokenScope[];

function fmt(value: string | null | undefined): string {
  if (!value) return "—";
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? "—" : date.toLocaleString();
}

// ApiTokensCard issues and revokes scoped machine credentials. The list never
// contains a secret: the plaintext token is shown once, right after creation.
export function ApiTokensCard() {
  const [tokens, setTokens] = React.useState<APIToken[]>([]);
  const [grantable, setGrantable] = React.useState<APITokenScope[]>(ALL_SCOPES);
  const [name, setName] = React.useState("");
  const [selected, setSelected] = React.useState<APITokenScope[]>([]);
  const [secret, setSecret] = React.useState<string | null>(null);
  const [copied, setCopied] = React.useState(false);
  const [loading, setLoading] = React.useState(true);
  const [creating, setCreating] = React.useState(false);
  const [revoking, setRevoking] = React.useState<number | null>(null);
  const [error, setError] = React.useState<string | null>(null);

  const refresh = React.useCallback(async () => {
    try {
      const res = await api.apiTokens();
      setTokens(res.tokens);
      if (res.scopes.length > 0) setGrantable(res.scopes);
      setError(null);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setLoading(false);
    }
  }, []);

  React.useEffect(() => {
    void refresh();
  }, [refresh]);

  const toggleScope = (scope: APITokenScope, on: boolean) => {
    setSelected((current) => (on ? [...current, scope] : current.filter((s) => s !== scope)));
  };

  const create = () => {
    const trimmed = name.trim();
    if (!trimmed || selected.length === 0) return;
    setCreating(true);
    setError(null);
    api
      .createAPIToken({ name: trimmed, scopes: selected })
      .then((res) => {
        setSecret(res.secret);
        setCopied(false);
        setName("");
        setSelected([]);
        toast.success(t('Created the API token "{name}"', { name: res.token.name }));
        return refresh();
      })
      .catch((e) => setError((e as Error).message))
      .finally(() => setCreating(false));
  };

  const copy = () => {
    if (!secret) return;
    void navigator.clipboard
      .writeText(secret)
      .then(() => {
        setCopied(true);
        toast.success(t("Copied the token to the clipboard"));
      })
      .catch(() => toast.error(t("Could not copy; select the token text and copy it manually")));
  };

  const revoke = (token: APIToken) => {
    if (
      !window.confirm(
        t(
          'Revoke "{name}"? Any program using it stops working on its next request, and the token cannot be restored.',
          { name: token.name },
        ),
      )
    ) {
      return;
    }
    setRevoking(token.id);
    setError(null);
    api
      .revokeAPIToken(token.id)
      .then(() => {
        toast.success(t('Revoked the API token "{name}"', { name: token.name }));
        return refresh();
      })
      .catch((e) => setError((e as Error).message))
      .finally(() => setRevoking(null));
  };

  const canCreate = name.trim() !== "" && selected.length > 0 && !creating;

  const tokenTable = () => {
    if (loading) {
      return <p className="text-muted-foreground text-sm">{t("Loading…")}</p>;
    }
    if (tokens.length === 0) {
      return (
        <p className="text-muted-foreground text-sm">
          {t("No API token yet. A program that drives ARTEX needs one instead of the operator password.")}
        </p>
      );
    }
    return (
      <Table aria-label={t("API tokens")}>
        <TableHeader>
          <TableRow>
            <TableHead>{t("Name")}</TableHead>
            <TableHead>{t("Scopes")}</TableHead>
            <TableHead>{t("Created")}</TableHead>
            <TableHead>{t("Last used")}</TableHead>
            <TableHead className="text-right">{t("Status")}</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {tokens.map((token) => (
            <TableRow key={token.id}>
              <TableCell className="font-mono text-xs">{token.name}</TableCell>
              <TableCell>
                <div className="flex flex-wrap gap-1">
                  {token.scopes.map((scope) => (
                    <Badge key={scope} variant="secondary" className="font-mono text-[10px]">
                      {scope}
                    </Badge>
                  ))}
                </div>
              </TableCell>
              <TableCell className="text-muted-foreground text-xs">{fmt(token.created_at)}</TableCell>
              <TableCell className="text-muted-foreground text-xs">{fmt(token.last_used_at)}</TableCell>
              <TableCell className="text-right">
                {token.revoked_at ? (
                  <Badge variant="outline" className="text-muted-foreground">
                    {t("Revoked")}
                  </Badge>
                ) : (
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    disabled={revoking === token.id}
                    onClick={() => revoke(token)}
                  >
                    <Trash2Icon data-icon="inline-start" />
                    {revoking === token.id ? t("Revoking…") : t("Revoke")}
                  </Button>
                )}
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    );
  };

  return (
    <Card className="mb-4 break-inside-avoid md:mb-6">
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-base">
          <KeyRoundIcon className="size-4" />
          {t("API tokens")}
        </CardTitle>
        <CardDescription>
          {t(
            "Credentials for programs that drive ARTEX over HTTP, so they never need the operator password. A token is a named principal with only the scopes you grant, it cannot approve a gated target, and changing the operator password does not revoke it — revoking the token does.",
          )}
          <br />
          {t(
            "Send it as Authorization: Bearer <token>. Only a hash is stored: the token is shown once, at creation, and cannot be read back.",
          )}
        </CardDescription>
      </CardHeader>
      <CardContent className="flex flex-col gap-4">
        {error && (
          <p className="text-destructive text-xs" role="alert">
            {t("API token request failed: {error}", { error })}
          </p>
        )}

        {secret && (
          <div className="flex flex-col gap-2 rounded-md border border-amber-500/30 bg-amber-500/10 p-3">
            <p className="text-xs font-medium text-amber-600 dark:text-amber-400">
              {t("Copy this token now — it is never shown again.")}
            </p>
            <div className="flex items-center gap-2">
              <code className="bg-background/70 min-w-0 flex-1 overflow-x-auto rounded px-2 py-1.5 font-mono text-xs break-all">
                {secret}
              </code>
              <Button type="button" variant="outline" size="sm" onClick={copy} className="shrink-0">
                {copied ? <CheckIcon data-icon="inline-start" /> : <CopyIcon data-icon="inline-start" />}
                {copied ? t("Copied") : t("Copy")}
              </Button>
            </div>
            <Button type="button" variant="ghost" size="sm" className="self-start" onClick={() => setSecret(null)}>
              {t("Dismiss")}
            </Button>
          </div>
        )}

        <div className="flex flex-col gap-3 border-b pb-4">
          <div className="flex items-end gap-2">
            <div className="flex min-w-0 flex-1 flex-col gap-1.5">
              <Label htmlFor="api-token-name" className="text-sm font-normal text-muted-foreground">
                {t("Name")}
              </Label>
              <Input
                id="api-token-name"
                autoComplete="off"
                spellCheck={false}
                placeholder={t("aegis-dispatcher")}
                value={name}
                disabled={creating}
                onChange={(e) => setName(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter" && canCreate) create();
                }}
              />
            </div>
            <Button type="button" onClick={create} disabled={!canCreate}>
              <PlusIcon data-icon="inline-start" />
              {creating ? t("Creating…") : t("Create")}
            </Button>
          </div>
          <p className="text-muted-foreground text-xs">
            {t(
              "Lower-case letters, digits, '.', '_' and '-' only. The name is the principal recorded in the audit trail.",
            )}
          </p>
          <div className="flex flex-col gap-2">
            <Label className="text-sm font-normal text-muted-foreground">{t("Scopes")}</Label>
            <div className="flex flex-col gap-1.5">
              {grantable.map((scope) => (
                <div key={scope} className="flex items-center gap-2">
                  <Checkbox
                    id={`api-token-scope-${scope}`}
                    checked={selected.includes(scope)}
                    disabled={creating}
                    onCheckedChange={(v) => toggleScope(scope, v === true)}
                  />
                  <Label htmlFor={`api-token-scope-${scope}`} className="text-sm font-normal text-muted-foreground">
                    <code className="font-mono text-xs">{scope}</code>
                    {" · "}
                    {SCOPE_LABELS[scope] ?? scope}
                  </Label>
                </div>
              ))}
            </div>
          </div>
        </div>

        {tokenTable()}
      </CardContent>
    </Card>
  );
}
