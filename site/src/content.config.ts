import { defineCollection } from 'astro:content';
import { glob, type Loader } from 'astro/loaders';
import { docsSchema } from '@astrojs/starlight/schema';
import { loadGuides } from '../guides.mjs';

const serverDocs: Loader = {
  name: 'server-docs',
  async load(context) {
    await glob({ pattern: '{index,404}.md', base: './src/content/docs' }).load(context);
    await loadGuides(context);
  },
};

export const collections = {
  docs: defineCollection({ loader: serverDocs, schema: docsSchema() }),
};
