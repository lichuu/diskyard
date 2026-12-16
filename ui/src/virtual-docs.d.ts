// The docs pages, built from docs/*.md by vite-plugin-docs.mjs.
declare module 'virtual:docs-index' {
  const pages: import('./lib/docs').DocsPage[];
  export default pages;
}

declare module 'virtual:docs-pages' {
  const html: Record<string, string>;
  export default html;
}
