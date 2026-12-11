import { copyFile, mkdir } from "node:fs/promises";
import { join } from "node:path";
import { build } from "esbuild";

const outdir = process.argv[2] ?? "dist";
await mkdir(outdir, { recursive: true });
await build({
  entryPoints: ["src/app.jsx"],
  bundle: true,
  minify: true,
  target: "es2020",
  outdir,
  define: { "process.env.NODE_ENV": JSON.stringify("production") },
});
await copyFile("index.html", join(outdir, "index.html"));
