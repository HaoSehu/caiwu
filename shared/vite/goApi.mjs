// The browser always calls its own origin. Only the development server knows
// the upstream address; no backend host or credentials belong in a JS bundle.
export function goApi(env) {
  const proxy = { '/api': { target: env.GO_API_ORIGIN || 'http://127.0.0.1:8080', changeOrigin: false } };
  return {
    name: 'caiwu_go_api',
    config: () => ({
      define: { 'import.meta.env.VITE_API_BASE_URL': JSON.stringify('/api/v1') },
      server: { proxy },
      preview: { proxy },
    }),
  };
}
