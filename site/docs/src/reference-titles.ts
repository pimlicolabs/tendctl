import { defineRouteMiddleware } from '@astrojs/starlight/route-data';

// A standalone result like “file” or “config” needs the context the
// sidebar gives it in the docs. Keep the exact identifier on the page.
export const onRequest = defineRouteMiddleware(({ locals }) => {
	const { id, entry, head, siteTitle } = locals.starlightRoute;
	let title;
	if (id.startsWith('reference/resources/')) title = `${entry.data.title} resource in HCL`;
	else if (id.startsWith('reference/go/')) title = `Go package ${entry.data.title}`;
	else return;

	for (const item of head) {
		if (item.tag === 'title') item.content = `${title} | ${siteTitle}`;
		if (item.attrs?.property === 'og:title') item.attrs.content = title;
	}
});
