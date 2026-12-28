# QuMine Server website

Astro and Starlight build the [homepage](https://server.qumine.io/) and the [documentation](https://server.qumine.io/docs/). Run these in this directory with Node.js 26.

```sh
npm ci --ignore-scripts
npm run build
npm run dev
```

## Where to edit

- **Guides** are in [docs/](../docs/quickstart.md). The security policy, changelog and contributor guide are at the repository root. The build reads them from there and rewrites relative links.
- **New guides** need an entry with their section in [guides.mjs](guides.mjs). Its order sets the tabs, the sidebar and the previous and next links.
- **The [values tables](../docs/values.md)** must match the chart. The build compares every key and default.
- **The [homepage](src/components/Hero.astro)** takes its versions and starter values from the [chart defaults](../charts/server/values.yaml) and [release pins](../charts/server/versions.json).
- **The 404 page** is [404.md](src/content/docs/404.md).

Restart the development server after you change a guide.

## Publish

`npm run build` also checks headings, internal links and anchors, and the links to the site from the three READMEs. The `Docs` check runs it for every [pull request](../.github/workflows/pull-request.yml). [Dev Release](../.github/workflows/dev-release.yml) deploys the site from `main` of the public repository, on a push or a manual run.

For the first deployment, set GitHub Pages to use GitHub Actions, set the custom domain to `server.qumine.io` and enforce HTTPS once the certificate is issued.

## Artwork

The README and the chart use the [full server rack](../docs/assets/logo.png). The header and favicon use a [closer render](../docs/assets/server-icon.png), which stays readable at small sizes. The homepage shows the workshop by day or at dusk, depending on the theme.

The rack and both scenes were rendered with Blender Cycles on a one-metre block grid. The textures on the server faces are original.

Block materials use [Vanilla Normals Renewed by Poudingue](https://github.com/Poudingue/Vanilla-Normals-Renewed) and the [CC0 16×16 Block Texture Set by ARoachIFoundOnMyPillow](https://opengameart.org/content/16x16-block-texture-set). The site contains the rendered scenes only.
