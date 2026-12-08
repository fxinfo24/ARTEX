"use client";

import { useEffect } from "react";

import { Button } from "@/components/ui/button";
import { t } from "@/i18n";

// Route-level error boundary: a render failure in any page is contained here
// instead of blanking the console. Next passes the error and a reset() that
// re-renders the segment, which is what the retry button calls.
export default function AppError({ error, reset }: { error: Error & { digest?: string }; reset: () => void }) {
  useEffect(() => {
    // The server logs its own copy; this keeps the browser console useful for the
    // operator who is looking at the broken page.
    console.error(error);
  }, [error]);

  return (
    <div className="flex h-dvh flex-col items-center justify-center space-y-2 text-center">
      <h1 className="font-semibold text-2xl">{t("Something went wrong.")}</h1>
      <p className="max-w-md text-muted-foreground">
        {t("This page failed to render. Your data is not affected; retry, and reload if it keeps happening.")}
      </p>
      {error.digest ? <p className="font-mono text-muted-foreground text-xs">{error.digest}</p> : null}
      <Button variant="outline" onClick={() => reset()}>
        {t("Try again")}
      </Button>
    </div>
  );
}
