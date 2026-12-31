import { defineConfig } from 'vitepress'

export default defineConfig({
  title: 'Kruda',
  description: 'Fast by default, type-safe by design — Go web framework',
  lang: 'en-US',
  base: '/',
  srcExclude: ['superpowers/**'],

  head: [
    ['link', { rel: 'icon', type: 'image/png', sizes: '32x32', href: '/favicon-32x32.png' }],
    ['link', { rel: 'icon', type: 'image/png', sizes: '16x16', href: '/favicon-16x16.png' }],
    ['link', { rel: 'apple-touch-icon', sizes: '180x180', href: '/apple-touch-icon.png' }],
    ['meta', { name: 'theme-color', content: '#c2191d' }],
    ['meta', { property: 'og:type', content: 'website' }],
    ['meta', { property: 'og:title', content: 'Kruda — Go Web Framework' }],
    ['meta', { property: 'og:description', content: 'Fast by default, type-safe by design. High-performance Go web framework with typed handlers, auto CRUD, and custom async I/O transport.' }],
    ['meta', { property: 'og:image', content: 'https://kruda.dev/kruda-og-v2.jpg' }],
    ['meta', { property: 'og:image:width', content: '1200' }],
    ['meta', { property: 'og:image:height', content: '630' }],
    ['meta', { property: 'og:image:alt', content: 'Kruda: fast by default, type-safe by design. The Kruda Garuda mascot carrying the Go gopher.' }],
    ['meta', { name: 'twitter:card', content: 'summary_large_image' }],
    // Cloudflare Web Analytics (cookieless) — manual beacon: kruda.dev is DNS-only, not proxied, so it is not auto-injected.
    ['script', { type: 'module', src: 'https://static.cloudflareinsights.com/beacon.min.js', 'data-cf-beacon': '{"token": "9d5d2aee2c6c41c8a4bcc3f355f8af96"}' }],
  ],

  themeConfig: {
    logo: { src: '/hero/mascot.webp', width: 24, height: 24, alt: '' },

    nav: [
      { text: 'Guide', link: '/guide/getting-started' },
      { text: 'API', link: '/api/app' },
      { text: 'Benchmarks', link: '/benchmarks/' },
      { text: 'GitHub', link: 'https://github.com/go-kruda/kruda' },
    ],

    sidebar: {
      '/guide/': [
        {
          text: 'Introduction',
          items: [
            { text: 'Getting Started', link: '/guide/getting-started' },
          ],
        },
        {
          text: 'Core Concepts',
          items: [
            { text: 'Routing', link: '/guide/routing' },
            { text: 'Typed Handlers', link: '/guide/handlers' },
            { text: 'Middleware', link: '/guide/middleware' },
            { text: 'Error Handling', link: '/guide/error-handling' },
          ],
        },
        {
          text: 'Features',
          items: [
            { text: 'Auto CRUD', link: '/guide/auto-crud' },
            { text: 'DI Container', link: '/guide/di-container' },
            { text: 'Transport', link: '/guide/transport' },
            { text: 'Wing Protocol Support', link: '/guide/wing-protocol-support' },
            { text: 'Security', link: '/guide/security' },
            { text: 'Performance', link: '/guide/performance' },
            { text: 'Wing Performance Advisor', link: '/guide/wing-advisor' },
            { text: 'Wing Database Tuning', link: '/guide/wing-database-tuning' },
          ],
        },
        {
          text: 'Ecosystem',
          items: [
            { text: 'Contrib Modules', link: '/guide/contrib' },
            { text: 'AI Integration', link: '/guide/ai-integration' },
          ],
        },
        {
          text: 'Migration',
          items: [
            { text: 'From Gin', link: '/guide/coming-from-gin' },
            { text: 'From Fiber', link: '/guide/coming-from-fiber' },
            { text: 'From Echo', link: '/guide/coming-from-echo' },
            { text: 'From stdlib', link: '/guide/coming-from-stdlib' },
          ],
        },
      ],
      '/api/': [
        {
          text: 'API Reference',
          items: [
            { text: 'App', link: '/api/app' },
            { text: 'Context', link: '/api/context' },
            { text: 'Handler', link: '/api/handler' },
            { text: 'Container', link: '/api/container' },
            { text: 'Resource', link: '/api/resource' },
            { text: 'Config', link: '/api/config' },
            { text: 'Error', link: '/api/error' },
            { text: 'Test Client', link: '/api/test-client' },
            { text: 'Health', link: '/api/health' },
          ],
        },
      ],
    },

    socialLinks: [
      { icon: 'github', link: 'https://github.com/go-kruda/kruda' },
    ],

    search: {
      provider: 'local',
    },

    footer: {
      message: 'Released under the MIT License.',
      copyright: 'Copyright 2026 Kruda Contributors',
    },
  },
})
