"use client";

// Root error boundary. It replaces the root layout when rendering the layout
// itself fails, so it must supply <html> and <body>, and it cannot rely on the
// stylesheet or the i18n provider the layout would have mounted.
export default function GlobalError({ error, reset }: { error: Error & { digest?: string }; reset: () => void }) {
  return (
    <html lang="en">
      <body
        style={{
          alignItems: "center",
          display: "flex",
          flexDirection: "column",
          fontFamily: "system-ui, sans-serif",
          gap: "0.5rem",
          height: "100vh",
          justifyContent: "center",
          margin: 0,
          textAlign: "center",
        }}
      >
        <h1 style={{ fontSize: "1.5rem", margin: 0 }}>ARTEX could not start this page</h1>
        <p style={{ color: "#666", margin: 0, maxWidth: "32rem" }}>
          The console hit an error while rendering. Retry, and if it keeps failing reload the page.
        </p>
        {error.digest ? <p style={{ color: "#999", fontFamily: "monospace", fontSize: "0.75rem" }}>{error.digest}</p> : null}
        <button onClick={() => reset()} style={{ border: "1px solid #ccc", cursor: "pointer", padding: "0.5rem 1rem" }}>
          Try again
        </button>
      </body>
    </html>
  );
}
