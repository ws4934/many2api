// Keyed by the first path segment, so preloadRoute can find a page by URL.
export const pageLoaders = {
  "system-logs": () => import("@/features/system-logs/system-logs-page"),
  "accounts": () => import("@/features/accounts/accounts-page"),
  "muse-register": () => import("@/features/muse-register/muse-register-page"),
  "chatgpt-register": () => import("@/features/chatgpt-register/chatgpt-register-page"),
  "request-audits": () => import("@/features/audits/request-audits-page"),
  "client-keys": () => import("@/features/client-keys/client-keys-page"),
  "creative-console": () => import("@/features/creative-console/creative-console-page"),
  "dashboard": () => import("@/features/dashboard/dashboard-page"),
  "docs": () => import("@/features/docs/api-docs-page"),
  "gallery": () => import("@/features/media/gallery-page"),
  "media-jobs": () => import("@/features/media/media-jobs-page"),
  "models": () => import("@/features/models/models-page"),
  "quality-guard": () => import("@/features/quality-guard/quality-guard-page"),
  "settings": () => import("@/features/settings/settings-page"),
};
export const loadAppShell = () => import("@/app/app-shell");

// preloadRoute starts downloading the app shell and the page for pathname
// while the session is still being restored, instead of after it.
export function preloadRoute(pathname: string) {
  const segment = pathname.split("/")[1] || "dashboard";
  void loadAppShell().catch(() => undefined);
  if (Object.hasOwn(pageLoaders, segment)) {
    void pageLoaders[segment as keyof typeof pageLoaders]().catch(() => undefined);
  }
}
