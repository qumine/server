import { defineRouteMiddleware } from '@astrojs/starlight/route-data';

export const onRequest = defineRouteMiddleware(({ locals }) => {
  const route = locals.starlightRoute;
  // Starlight resolves labels, URLs and current links before this hook.
  for (const group of route.sidebar) {
    if (group.type !== 'group') continue;
    const items = group.entries.filter(item => item.type === 'link');
    const index = items.findIndex(item => item.isCurrent);
    if (index < 0) continue;
    route.sidebar = [group];
    route.pagination = { prev: items[index - 1], next: items[index + 1] };
    break;
  }
});
