import { createHash } from "node:crypto";
import { mkdir, readFile, writeFile } from "node:fs/promises";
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
const assets = await Promise.all(["app.js", "app.css"].map((file) => readFile(join(outdir, file))));
const fingerprint = createHash("sha256");
for (const asset of assets) fingerprint.update(asset);
const version = fingerprint.digest("hex").slice(0, 16);
const page = await readFile("index.html", "utf8");
await writeFile(join(outdir, "index.html"), page.replace(/app\.(js|css)(?=")/g, (asset) => `${asset}?v=${version}`));
