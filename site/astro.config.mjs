import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';
import { analytics } from './analytics.mjs';
import { sections } from './guides.mjs';
import { docSlug, site } from './url.mjs';

const preview = new URL('/images/logo.png', site).href;

export default defineConfig({
  site: site.origin,
  trailingSlash: 'always',
  integrations: [
    starlight({
      title: 'QuMine Server',
      head: [
        { tag: 'meta', attrs: { property: 'og:image', content: preview } },
        { tag: 'meta', attrs: { property: 'og:image:alt', content: 'QuMine Server rack' } },
        { tag: 'meta', attrs: { name: 'twitter:image', content: preview } },
        analytics,
      ],
      favicon: '/images/server-icon.png',
      social: [
        { icon: 'github', label: 'GitHub', href: 'https://github.com/qumine/server' },
        { icon: 'discord', label: 'QuMine Discord', href: 'https://discord.gg/BaHJGws575' },
      ],
      routeMiddleware: './src/sections.ts',
      components: {
        Header: './src/components/Header.astro',
        Footer: './src/components/Footer.astro',
        Hero: './src/components/Hero.astro',
        SiteTitle: './src/components/SiteTitle.astro',
      },
      expressiveCode: {
        defaultProps: { overridesByLang: { 'sh,bash,yaml': { wrap: true } } },
      },
      customCss: ['./src/styles/theme.css'],
      sidebar: sections.map(({ label, items }) => ({ label, items: items.map(docSlug) })),
    }),
  ],
});
