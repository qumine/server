// Keep the Markdown readable on GitHub. Only these sources ship to Pages.
import { readFile } from 'node:fs/promises';
import { posix as path } from 'node:path';
import { docSlug } from './url.mjs';

const repo = 'https://github.com/qumine/server';
const pages = {
  'docs/quickstart.md': ['Guides', 'Your first server', 'Install Paper with Helm, join your Minecraft world locally and remove the release safely.'],
  'docs/compose.md': ['Guides', 'Docker Compose', 'Start Paper locally with Docker Compose, join the game and verify that the world survives a restart.'],
  'docs/helm.md': ['Guides', 'Install with Helm', 'Select a runtime, install server packs and connect Bedrock players with Geyser.'],
  'docs/compatibility.md': ['Guides', 'Versions and upgrades', 'Check game and loader compatibility, preview an upgrade and lock a verified installation.'],
  'docs/customize.md': ['Guides', 'Settings and addons', 'Apply Paper settings and verified plugin or mod downloads to an existing release.'],
  'docs/bedrock.md': ['Guides', 'Bedrock Dedicated Server', 'Publish both Bedrock ports, test a player connection and manage resource and behavior packs.'],
  'docs/voice.md': ['Guides', 'Shared voice chat', 'Connect a compatible Simple Voice Chat server to a shared QuMine Gateway.'],
  'docs/operations.md': ['Operations', 'Console and status', 'Inspect startup logs, enable the private agent API and send console commands.'],
  'docs/worlds.md': ['Operations', 'World storage', 'Stop and restart a world, reuse a claim or retire an installation safely.'],
  'docs/backups.md': ['Operations', 'Backup and restore', 'Create and verify an archive, then restore it to a separate Kubernetes volume.'],
  'docs/monitoring.md': ['Operations', 'Logs and metrics', 'Scrape private Prometheus metrics and interpret Server and mirror logs.'],
  'docs/troubleshooting.md': ['Operations', 'Troubleshooting', 'Diagnose a pending Pod, a failed installation or a player connection problem.'],
  'docs/mirror.md': ['Operations', 'Download mirror', 'Install and maintain a private cache of verified game downloads.'],
  'docs/reference.md': ['Reference', 'Reference index', 'Find chart settings, runtime behavior, HTTP endpoints and archive limits.'],
  'docs/values.md': ['Reference', 'Helm values', 'Look up chart defaults, accepted values and examples for storage, networking, access and content.'],
  'docs/runtime.md': ['Reference', 'Agent and startup', 'Look up agent commands, configuration ownership, JVM sizing and upgrade checks.'],
  'docs/content.md': ['Reference', 'Mods and modpacks', 'Check loader requirements, pack destinations, archive limits and startup failures.'],
  'docs/images.md': ['Reference', 'Images and downloads', 'Understand the Wolfi runtime images, installation cache, download verification and proxy support.'],
  'docs/api.md': ['Reference', 'HTTP API', 'Call the private agent API for status, logs, files, commands, backups and save pauses.'],
  'docs/status.md': ['Reference', 'Status fields', 'Interpret installation phases, cache activity, resource use, player lists and game measurements.'],
  'docs/jobs.md': ['Reference', 'Archive jobs', 'Check upload limits, archive exclusions, restore formats and dimension reset rules.'],
  'CHANGELOG.md': ['Project', 'Changelog', 'Review QuMine Server release changes and migration steps for existing worlds.'],
  'docs/releases.md': ['Project', 'Verify a release', 'Verify release checksums, chart provenance and multi-platform runtime image digests.'],
  'SECURITY.md': ['Project', 'Security reports', 'Report a vulnerability privately and share a safe reproduction.'],
  'CONTRIBUTING.md': ['Project', 'Contributing', 'Build and test QuMine Server locally and prepare a contribution.'],
  'docs/ci.md': ['Project', 'Pull request checks', 'Understand the checks on pull requests, documentation updates and merge groups.'],
};

const slug = (source) => path.basename(source, '.md').toLowerCase();

export const sections = Object.entries(Object.groupBy(Object.keys(pages), (source) => pages[source][0]))
  .map(([label, sources]) => ({ label, items: sources.map(slug) }));

export const assets = [
  'charts/server/values.yaml',
  'charts/server/versions.json',
  'catalog/release.txt',
  'docs/assets/logo.png',
  'docs/assets/server-icon.png',
];

function link(source, href) {
  if (/^(?:https?:|mailto:|#)/.test(href)) return href;
  const [file, fragment] = href.split('#');
  const name = path.normalize(path.join(path.dirname(source), file));
  const hash = fragment ? '#' + fragment : '';
  if (pages[name]) return '/' + docSlug(slug(name)) + '/' + hash;
  if (assets.includes(name)) {
    return (name.startsWith('docs/') ? '/images/' : '/downloads/') + path.basename(name);
  }
  return repo + (name.endsWith('/') ? '/tree/main/' : '/blob/main/') + name + hash;
}

// Keep links relative on GitHub and resolve them for Pages only at render time.
export async function loadGuides({ config, parseData, renderMarkdown, store }) {
  for (const [source, [, label, description]] of Object.entries(pages)) {
    const filePath = '../' + source;
    const fileURL = new URL(filePath, config.root);
    const id = docSlug(slug(source));
    const text = await readFile(fileURL, 'utf8');
    const title = text.match(/^# (.+)/)?.[1];
    if (!title) throw new Error('Missing top-level heading in ' + source);
    const body = text.replace(/^# [^\n]+\n/, '')
        .replace(/\]\(([^)\s]+)\)/g, (_, href) => '](' + link(source, href) + ')')
        .replace(/^```promql$/gm, '```text'); // Expressive Code has no PromQL grammar.
    const data = await parseData({
      id,
      filePath,
      data: { title, description, editUrl: repo + '/edit/main/' + source, sidebar: { label } },
    });
    const rendered = await renderMarkdown(body, { fileURL });
    store.set({ id, body, data, rendered, filePath });
  }
}
