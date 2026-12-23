import { readFile } from 'node:fs/promises';
import { fileURLToPath, pathToFileURL } from 'node:url';
import path from 'node:path';

// Resolve the pinned source's bundler-style imports without installing dependencies
// or changing the storage checkout. Node strips the TypeScript types itself.
export async function resolve(specifier, context, nextResolve) {
  if (specifier === '@vercel/global-config-fs') {
    return { url: pathToFileURL(path.join(process.env.STORAGE_CHECKOUT, 'packages/global-config-fs/index.node.js')).href, shortCircuit: true };
  }
  if (specifier.startsWith('.') && !path.extname(specifier)) {
    const base = new URL(specifier, context.parentURL);
    try {
      await readFile(fileURLToPath(new URL(`${base.href}.ts`)));
      return { url: `${base.href}.ts`, shortCircuit: true };
    } catch {
      return { url: new URL(`${base.href}/index.ts`).href, shortCircuit: true };
    }
  }
  return nextResolve(specifier, context);
}

export async function load(url, context, nextLoad) {
  if (url.endsWith('/packages/global-config/package.json')) {
    const json = JSON.parse(await readFile(fileURLToPath(url), 'utf8'));
    return { format: 'module', source: `export const name = ${JSON.stringify(json.name)}; export const version = ${JSON.stringify(json.version)};`, shortCircuit: true };
  }
  return nextLoad(url, context);
}
