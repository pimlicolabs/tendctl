import starlight from '@astrojs/starlight';
import { defineConfig } from 'astro/config';
import starlightLinksValidator from 'starlight-links-validator';

import goPackages from './src/go-packages.json' with { type: 'json' };
import resourceTypes from './src/resource-types.json' with { type: 'json' };
import codeTheme from './src/styles/code-theme.json' with { type: 'json' };

const fonts =
	'https://fonts.googleapis.com/css2?family=Inter:wght@400;500;600&family=JetBrains+Mono:wght@400;700&family=Space+Grotesk:wght@500;600;700&display=swap';

export default defineConfig({
	site: 'https://tendctl.dev',
	base: '/docs',
	trailingSlash: 'always',
	integrations: [
		starlight({
			title: 'tend docs',
			description: 'Declarative, stateful configuration for Linux hosts and Macs in HCL.',
			favicon: '/favicon.svg',
			social: [{ icon: 'github', label: 'GitHub', href: 'https://github.com/pimlicolabs/tendctl' }],
			head: [
				{ tag: 'meta', attrs: { property: 'og:image', content: 'https://tendctl.dev/social.png' } },
				{ tag: 'meta', attrs: { property: 'og:image:alt', content: 'tend · Declarative configuration management for Linux and macOS' } },
				{ tag: 'link', attrs: { rel: 'preconnect', href: 'https://fonts.gstatic.com', crossorigin: true } },
				{ tag: 'link', attrs: { rel: 'stylesheet', href: fonts } },
			],
			customCss: ['./src/styles/theme.css'],
			routeMiddleware: './src/reference-titles.ts',
			components: { SiteTitle: './src/components/SiteTitle.astro' },
			expressiveCode: {
				themes: [codeTheme],
				styleOverrides: {
					borderRadius: '10px',
					borderColor: '#2A2E33',
					codeBackground: '#15171A',
					codeFontFamily: "'JetBrains Mono', ui-monospace, monospace",
					codeFontSize: '0.84rem',
					codeLineHeight: '1.65',
					frames: {
						shadowColor: 'transparent',
						editorTabBarBackground: '#15171A',
						editorActiveTabBackground: '#15171A',
						editorActiveTabIndicatorTopColor: 'transparent',
						editorActiveTabIndicatorBottomColor: '#8FD3A6',
						editorTabBarBorderBottomColor: '#2A2E33',
						terminalBackground: '#15171A',
						terminalTitlebarBackground: '#15171A',
						terminalTitlebarBorderBottomColor: '#2A2E33',
					},
				},
			},
			plugins: [starlightLinksValidator()],
			sidebar: [
				{ label: 'Start here', items: ['index', 'install', 'quickstart', 'how-it-works', 'compare'] },
				{
					label: 'Guides',
					items: [
						'guides/writing-configs',
						'guides/modules',
						'guides/fleets',
						'guides/files',
						'guides/packages',
						'guides/users-and-access',
						'guides/services',
						'guides/macos',
						'guides/providers',
						'guides/docker',
						'guides/secrets-and-data',
						'guides/existing-hosts',
						'guides/ci',
					],
				},
				{
					label: 'Go SDK',
					items: ['sdk', 'sdk/graphs', 'sdk/targets', 'sdk/plan-and-apply', 'sdk/fleets', 'sdk/providers'],
				},
				{
					label: 'Reference',
					items: [
						'reference/config-language',
						'reference/fleet-file',
						'reference/meta-arguments',
						{ label: 'Resource types', items: ['reference/resources', ...resourceTypes] },
						'reference/facts',
						'reference/functions',
						'reference/cli',
						{ label: 'Go packages', items: ['reference/go', ...goPackages] },
					],
				},
			],
		}),
	],
});
