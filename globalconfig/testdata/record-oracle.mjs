import { readFile, writeFile } from 'node:fs/promises';
import { pathToFileURL } from 'node:url';
import path from 'node:path';

let current;
globalThis.fetch = async (input, init = {}) => {
  const url = new URL(input);
  if (url.origin !== 'https://example.test') throw new Error('unexpected origin');
  const headers = new Headers(init.headers);
  const selected = {};
  for (const name of ['authorization', 'cache-control', 'x-edge-config-sdk', 'x-edge-config-vercel-env', 'x-edge-config-min-updated-at', 'if-none-match']) {
    if (headers.has(name)) selected[name] = headers.get(name);
  }
  if (selected.authorization !== 'Bearer synthetic-token') throw new Error('unexpected authorization');
  selected.authorization = 'Bearer <token>';
  if (selected['x-edge-config-sdk']) selected['x-edge-config-sdk'] = '<sdk>';
  current.requests.push({ method: init.method || 'GET', path: url.pathname, query: url.search.slice(1), headers: selected });
  const response = current.response;
  return new Response(init.method === 'HEAD' ? null : response.body, { status: response.status, headers: response.headers });
};

process.env.NODE_ENV = 'production';
delete process.env.VERCEL_ENV;
delete process.env.AWS_LAMBDA_FUNCTION_NAME;
delete process.env.GLOBAL_CONFIG_DISABLE_DEVELOPMENT_SWR;
delete process.env.EDGE_CONFIG_DISABLE_DEVELOPMENT_SWR;
const entry = path.join(process.env.STORAGE_CHECKOUT, 'packages/global-config/src/index.ts');
const { createClient } = await import(pathToFileURL(entry).href);

const cases = [
  { name: 'get-object', operation: 'get', key: 'feature', response: { status: 200, headers: {}, body: '{"enabled":true,"count":3}' } },
  { name: 'get-null', operation: 'get', key: 'nullable', response: { status: 200, headers: {}, body: 'null' } },
  { name: 'get-missing', operation: 'get', key: 'missing', response: { status: 404, headers: { 'x-edge-config-digest': 'synthetic-digest' }, body: '' } },
  { name: 'get-store-missing', operation: 'get', key: 'feature', response: { status: 404, headers: {}, body: '' } },
  { name: 'get-unauthorized', operation: 'get', key: 'feature', response: { status: 401, headers: {}, body: '' } },
  { name: 'get-blank', operation: 'get', key: '  ', response: { status: 200, headers: {}, body: 'null' } },
  { name: 'get-consistent', operation: 'get', key: 'feature', consistent: true, response: { status: 200, headers: {}, body: 'true' } },
  { name: 'get-root-path', operation: 'get', key: 'feature', rootPath: true, response: { status: 200, headers: {}, body: 'true' } },
  { name: 'get-implicit-root-path', operation: 'get', key: 'feature', implicitRootPath: true, response: { status: 200, headers: {}, body: 'true' } },
  { name: 'has-hit', operation: 'has', key: 'feature', response: { status: 200, headers: {}, body: '' } },
  { name: 'has-missing', operation: 'has', key: 'missing', response: { status: 404, headers: { 'x-edge-config-digest': 'synthetic-digest' }, body: '' } },
  { name: 'get-all', operation: 'getAll', response: { status: 200, headers: {}, body: '{"feature":true,"nullable":null}' } },
  { name: 'get-all-subset', operation: 'getAll', keys: ['feature', ' ', 'a&b', 'feature'], response: { status: 200, headers: {}, body: '{"feature":true,"a&b":null}' } },
  { name: 'get-all-empty', operation: 'getAll', keys: [], response: { status: 200, headers: {}, body: '{}' } },
  { name: 'digest', operation: 'digest', response: { status: 200, headers: {}, body: '"synthetic-digest"' } },
];

for (const test of cases) {
  current = test;
  test.requests = [];
  const connection = test.implicitRootPath
    ? 'https://example.test?id=ecfg_example&token=synthetic-token'
    : test.rootPath
      ? 'https://example.test/?id=ecfg_example&token=synthetic-token'
      : 'https://example.test/ecfg_example?token=synthetic-token';
  const client = createClient(connection);
  const options = test.consistent ? { consistentRead: true } : undefined;
  try {
    let value;
    if (test.operation === 'get') value = await client.get(test.key, options);
    else if (test.operation === 'has') value = await client.has(test.key, options);
    else if (test.operation === 'getAll') value = await client.getAll(test.keys, options);
    else value = await client.digest(options);
    test.output = value === undefined ? { kind: 'missing' } : { kind: 'value', value };
  } catch (error) {
    if (error.message === '@vercel/global-config: Unauthorized') test.output = { kind: 'unauthorized' };
    else if (error.message === '@vercel/global-config: Global Config not found') test.output = { kind: 'store-missing' };
    else throw error;
  }
}

const fixture = `${JSON.stringify({ revision: '8b782e8051680dd933a73f35a5eae438e86f98e7', cases }, null, 2)}\n`;
const target = new URL('./oracle.json', import.meta.url);
if (process.argv[2] === '--write') {
  await writeFile(target, fixture);
  console.log('Wrote oracle.json');
} else if (process.argv.length === 2 || process.argv[2] === '--check') {
  if (await readFile(target, 'utf8') !== fixture) throw new Error('oracle.json differs; inspect and use --write to regenerate');
  console.log('oracle.json matches');
} else {
  throw new Error('usage: record-oracle.sh [--check|--write]');
}
