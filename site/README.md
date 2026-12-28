# QuMine Server website

The [homepage](https://server.qumine.io/) and [documentation](https://server.qumine.io/docs/) are built by Astro and Starlight. Use Node.js 26 and npm in this directory.

```sh
npm ci --ignore-scripts
npm run build
npm run dev
```

## Where to edit

- Write guides in [docs/](../docs/quickstart.md). Both packaged charts and the repository README link to the published guides. The [Helm guide](../docs/helm.md) and [mirror guide](../docs/mirror.md) live alongside the agent reference.
- Keep [Helm defaults](../charts/server/values.yaml), [release pins](../charts/server/versions.json) and the [release list](../catalog/release.txt) in their original files. The [homepage](src/components/Hero.astro) uses the defaults and pins to generate starter values.
- Edit the security policy, changelog and contributor guide at the repository root.

Register new guides in [guides.mjs](guides.mjs) with their section. The build loads the original Markdown, rewrites relative links and checks the generated HTML and links from all three READMEs. The guide order drives the tabs, sidebar and page links. Keep the [values tables](../docs/values.md) in sync with the chart. The checker compares each dotted key and JSON-formatted default. Restart the development server after changing imported documentation.

## Publish

The `Docs` check in [Pull Request](../.github/workflows/pull-request.yml) verifies internal links and heading anchors. [Dev Release](../.github/workflows/dev-release.yml) deploys the site, only from the public repository’s main branch. Configure GitHub Pages to use GitHub Actions, set the custom domain to `server.qumine.io`, then enforce HTTPS after certificate issuance. The workflow can also be dispatched manually on main.

## Analytics

[analytics.mjs](analytics.mjs) adds our self-hosted [Plausible](https://plausible.io/data-policy) to every page. It counts page views and outbound link clicks without cookies. The script loads only on `server.qumine.io`, so local builds send nothing.

## Artwork

The README and server chart use the [full server rack](../docs/assets/logo.png). The header and favicon show a [closer render](../docs/assets/server-icon.png) so the three bays stay distinct at small sizes.

The rack and both workshop scenes were rendered with Blender Cycles on a one-metre block grid. The server faces use original pixel textures for drive trays, intake vents and activity lights. The site selects the daylight or dusk illustration to match its active theme.

Block materials use [Vanilla Normals Renewed by Poudingue](https://github.com/Poudingue/Vanilla-Normals-Renewed) and the [CC0 16×16 Block Texture Set by ARoachIFoundOnMyPillow](https://opengameart.org/content/16x16-block-texture-set). The site contains the rendered scenes only.
