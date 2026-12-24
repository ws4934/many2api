import { lazy, Suspense, type ComponentType, type LazyExoticComponent } from "react";

import { pageLoaders, loadAppShell } from "@/app/page-loaders";
import { Spinner } from "@/components/ui/spinner";

const LoginPage = lazyNamed(() => import("@/features/auth/login-page"), "LoginPage");
const SystemLogsPage = lazyNamed(pageLoaders["system-logs"], "SystemLogsPage");
const AccountsPage = lazyNamed(pageLoaders["accounts"], "AccountsPage");
const MuseRegisterPage = lazyNamed(pageLoaders["muse-register"], "MuseRegisterPage");
const ChatGPTRegisterPage = lazyNamed(pageLoaders["chatgpt-register"], "ChatGPTRegisterPage");
const AppShell = lazyNamed(loadAppShell, "AppShell");
const RequestAuditsPage = lazyNamed(pageLoaders["request-audits"], "RequestAuditsPage");
const ClientKeysPage = lazyNamed(pageLoaders["client-keys"], "ClientKeysPage");
const CreativeConsolePage = lazyNamed(pageLoaders["creative-console"], "CreativeConsolePage");
const DashboardPage = lazyNamed(pageLoaders["dashboard"], "DashboardPage");
const ApiDocsPage = lazyNamed(pageLoaders["docs"], "ApiDocsPage");
const GalleryPage = lazyNamed(pageLoaders["gallery"], "GalleryPage");
const MediaJobsPage = lazyNamed(pageLoaders["media-jobs"], "MediaJobsPage");
const ModelsPage = lazyNamed(pageLoaders["models"], "ModelsPage");
const QualityGuardPage = lazyNamed(pageLoaders["quality-guard"], "QualityGuardPage");
const SettingsPage = lazyNamed(pageLoaders["settings"], "SettingsPage");

function lazyNamed<T extends Record<K, ComponentType>, K extends keyof T>(loader: () => Promise<T>, exportName: K): LazyExoticComponent<T[K]> {
  return lazy(async () => ({ default: (await loader())[exportName] }));
}

function DeferredPage({ page: Page }: { page: ComponentType }) {
  return <Suspense fallback={<PageLoadingFallback />}><Page /></Suspense>;
}

export function DeferredLoginPage() {
  return <Suspense fallback={<PageLoadingFallback fullScreen />}><LoginPage /></Suspense>;
}

export function DeferredAccountsPage() {
  return <DeferredPage page={AccountsPage} />;
}

export function DeferredAppShell() {
  return <Suspense fallback={<PageLoadingFallback fullScreen />}><AppShell /></Suspense>;
}

export function DeferredMuseRegisterPage() {
  return <DeferredPage page={MuseRegisterPage} />;
}

export function DeferredChatGPTRegisterPage() {
  return <DeferredPage page={ChatGPTRegisterPage} />;
}

export function DeferredDashboardPage() {
  return <DeferredPage page={DashboardPage} />;
}

export function DeferredModelsPage() {
  return <DeferredPage page={ModelsPage} />;
}

export function DeferredQualityGuardPage() {
  return <DeferredPage page={QualityGuardPage} />;
}

export function DeferredClientKeysPage() {
  return <DeferredPage page={ClientKeysPage} />;
}

export function DeferredCreativeConsolePage() {
  return <DeferredPage page={CreativeConsolePage} />;
}

export function DeferredRequestAuditsPage() {
  return <DeferredPage page={RequestAuditsPage} />;
}

export function DeferredGalleryPage() {
  return <DeferredPage page={GalleryPage} />;
}

export function DeferredMediaJobsPage() {
  return <DeferredPage page={MediaJobsPage} />;
}

export function DeferredApiDocsPage() {
  return <DeferredPage page={ApiDocsPage} />;
}

export function DeferredSettingsPage() {
  return <DeferredPage page={SettingsPage} />;
}

function PageLoadingFallback({ fullScreen = false }: { fullScreen?: boolean }) {
  return (
    <div className={fullScreen ? "flex min-h-screen items-center justify-center bg-background" : "flex min-h-[calc(100vh-7rem)] items-center justify-center lg:min-h-[calc(100vh-10rem)]"}>
      <Spinner className="size-5" />
    </div>
  );
}

export function DeferredSystemLogsPage() { return <DeferredPage page={SystemLogsPage} />; }
