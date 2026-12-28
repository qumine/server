// Keep the Markdown readable on GitHub. Only these sources ship to Pages.
import { readFile } from 'node:fs/promises';
import { posix as path } from 'node:path';
import { docSlug } from './url.mjs';

const repo = 'https://github.com/qumine/server';
const pages = {
  'docs/quickstart.md': ['Guides', 'Your first server', 'Install Paper with Helm, join the world from your computer and remove it again.'],
  'docs/compose.md': ['Guides', 'Docker Compose', 'Run Paper on your own computer with Docker Compose and check that the world survives a restart.'],
  'docs/helm.md': ['Guides', 'Install with Helm', 'Choose a game version, install modpacks and let Bedrock players join with the Helm chart.'],
  'docs/compatibility.md': ['Guides', 'Versions and upgrades', 'See which game and loader versions run, preview an upgrade and lock an installation.'],
  'docs/customize.md': ['Guides', 'Settings and addons', 'Change Paper settings and add plugins, mods or packs to an existing release.'],
  'docs/bedrock.md': ['Guides', 'Bedrock Dedicated Server', 'Set up both Bedrock ports, add resource and behavior packs and test a connection.'],
  'docs/voice.md': ['Guides', 'Shared voice chat', 'Give Simple Voice Chat its own port or share one through QuMine Gateway.'],
  'docs/operations.md': ['Operations', 'Console and status', 'Follow the startup logs, enable the private agent API and send console commands.'],
  'docs/worlds.md': ['Operations', 'World storage', 'Stop and restart a world, move an existing one or delete it for good.'],
  'docs/backups.md': ['Operations', 'Backup and restore', 'Create and verify an archive, then restore it to a separate volume.'],
  'docs/monitoring.md': ['Operations', 'Logs and metrics', 'Scrape the private Prometheus metrics, alert on low space and read the logs.'],
  'docs/troubleshooting.md': ['Operations', 'Troubleshooting', 'Fix a waiting Pod, a failed start or a connection problem.'],
  'docs/mirror.md': ['Operations', 'Download mirror', 'Run a private cache of verified game downloads for several servers.'],
  'docs/reference.md': ['Reference', 'Reference index', 'Find chart settings, agent behavior, HTTP endpoints and limits.'],
  'docs/values.md': ['Reference', 'Helm values', 'Every chart setting with its default and accepted values.'],
  'docs/runtime.md': ['Reference', 'Agent and startup', 'Agent commands, configuration files, managed settings, JVM sizing and upgrade checks.'],
  'docs/content.md': ['Reference', 'Mods and modpacks', 'Loader rules, pack formats, limits and failure reasons.'],
  'docs/images.md': ['Reference', 'Images and downloads', 'What the runtime images contain, how games are cached and how to use a proxy.'],
  'docs/api.md': ['Reference', 'HTTP API', 'Read status and logs, edit files, send commands and start backups over HTTP.'],
  'docs/status.md': ['Reference', 'Status fields', 'What each status field means, from installation phases to tick rates and player lists.'],
  'docs/jobs.md': ['Reference', 'Archive jobs', 'Upload limits, archive contents, restore rules and terrain resets.'],
  'CHANGELOG.md': ['Project', 'Changelog', 'Changes in each QuMine Server release and the steps for existing worlds.'],
  'docs/releases.md': ['Project', 'Verify a release', 'Verify the checksums and provenance of a release, its chart and its images.'],
  'SECURITY.md': ['Project', 'Security reports', 'Report a vulnerability in private.'],
  'CONTRIBUTING.md': ['Project', 'Contributing', 'Set up a checkout, run the checks and open a pull request.'],
  'docs/ci.md': ['Project', 'Pull request checks', 'What the checks on pull requests and merge groups cover.'],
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
