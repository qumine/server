import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';
import { docSlug, site } from './url.mjs';

export default defineConfig({
  site: site.origin,
  trailingSlash: 'always',
  integrations: [
    starlight({
      title: 'QuMine Server',
      favicon: '/images/server-icon.png',
      social: [
        { icon: 'github', label: 'GitHub', href: 'https://github.com/qumine/server' },
        { icon: 'discord', label: 'QuMine Discord', href: 'https://discord.gg/BaHJGws575' },
      ],
      components: {
        Hero: './src/components/Hero.astro',
        SiteTitle: './src/components/SiteTitle.astro',
      },
      expressiveCode: {
        defaultProps: { overridesByLang: { 'sh,bash,yaml': { wrap: true } } },
      },
      customCss: ['./src/styles/theme.css'],
      sidebar: [
        { label: 'Start here', items: ['quickstart', 'helm', 'compatibility'] },
        { label: 'Build your world', items: ['customize', 'bedrock', 'worlds'] },
        { label: 'Operations', items: ['operations', 'monitoring', 'troubleshooting', 'mirror'] },
        { label: 'Reference', items: ['reference', 'values', 'changelog'] },
        { label: 'Project', items: ['contributing', 'ci', 'releases', 'security'] },
      ].map(({ label, items }) => ({ label, items: items.map(docSlug) })),
    }),
  ],
});
