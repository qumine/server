// Check the generated HTML, including links from Starlight navigation and
// rewritten repository Markdown. External sites stay out of the build.
import assert from 'node:assert/strict';
import { parse as parseYaml } from 'yaml';
import { readFileSync, readdirSync, statSync } from 'node:fs';
import { parse } from 'parse5';
import { site } from './url.mjs';

const anchors = new Map();
const headings = new Map();
const links = [];
const text = (node) => node.value ?? (node.childNodes ?? []).map(text).join('');
function inspect(node, page) {
  if (node.tagName === 'h1') headings.get(page).push(text(node).trim());
  for (const { name, value } of node.attrs ?? []) {
    if (name === 'id') anchors.get(page).add(value);
    if (name === 'href' || name === 'src') links.push([page, value]);
  }
  for (const child of node.childNodes ?? []) inspect(child, page);
}

for (const file of readdirSync('dist', { recursive: true })) {
  if (!file.endsWith('.html')) continue;
  // Astro emits the canonical /404/ route as GitHub Pages' 404.html.
  const route = file === '404.html' ? '404/' : file.replace(/index\.html$/, '');
  const page = new URL(route, site).href;
  anchors.set(page, new Set());
  headings.set(page, []);
  const html = readFileSync('dist/' + file, 'utf8');
  if (html.includes("plausible?.('404')") !== (file === '404.html')) {
    throw new Error('Expected the 404 event on the 404 page only: ' + page);
  }
  inspect(parse(html), page);
}

// Check the links into Pages from the repository and chart READMEs.
for (const file of ['README.md', 'charts/server/README.md', 'charts/mirror/README.md']) {
  const markdown = readFileSync('../' + file, 'utf8');
  for (const [href] of markdown.matchAll(/https:\/\/server\.qumine\.io\/[^)"\s]*/g)) {
    links.push([new URL(file, site).href, href]);
  }
}

for (const [page, titles] of headings) {
  if (titles.length !== 1 || !titles[0]) throw new Error('Expected one non-empty h1 on ' + page);
}

const missing = new Set();
for (const route of ['/', '/docs/']) {
  if (!anchors.has(new URL(route, site).href)) missing.add(route);
}
for (const [page, href] of links) {
  const url = new URL(href, page);
  if (url.origin !== site.origin) continue;
  const fragment = decodeURIComponent(url.hash.slice(1));
  url.hash = url.search = '';
  const file = decodeURIComponent(url.pathname.slice(1));
  const ids = anchors.get(url.href);
  // A page's directory without the final slash is no file: its anchors would go unchecked.
  if (ids ? fragment && !ids.has(fragment) : !statSync('dist/' + file, { throwIfNoEntry: false })?.isFile()) {
    missing.add(page + ' → ' + href);
  }
}
if (missing.size) throw new Error('Broken local links\n' + [...missing].join('\n'));
console.log('Checked links and anchors in ' + anchors.size + ' pages.');

// Compare typed defaults in the GitHub-readable table with every chart leaf.
function defaults(map, prefix = '') {
  return Object.entries(map).flatMap(([key, value]) => {
    const path = prefix + key;
    if (value && typeof value === 'object' && !Array.isArray(value) && Object.keys(value).length) {
      return defaults(value, path + '.');
    }
    return [path + '=' + JSON.stringify(value)];
  });
}
const values = readFileSync('../docs/values.md', 'utf8');
const rows = [...values.matchAll(/^\| `([\w.]+)` \| [^|]+ \| `([^`]+)` \|/gm)];
assert.deepEqual(
  rows.map(([, key, value]) => key + '=' + value).sort(),
  defaults(parseYaml(readFileSync('../charts/server/values.yaml', 'utf8'))).sort(),
  'Update docs/values.md to match the chart defaults'
);
