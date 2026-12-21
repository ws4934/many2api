import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { Navigate, Outlet, useLocation } from "react-router-dom";
import { useTranslation } from "react-i18next";

import { preloadRoute } from "@/app/page-loaders";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { useAuth } from "@/shared/auth/use-auth";

export function AuthBoundary() {
  const { admin, status, retryRestore } = useAuth();
  const location = useLocation();
  const restoring = status === "restoring";
  useEffect(() => {
    if (restoring) preloadRoute(location.pathname);
  }, [restoring, location.pathname]);

  if (status === "restoring") {
    return <RestoringScreen />;
  }

  if (status === "anonymous") {
    return <Navigate to="/login" replace state={{ from: location.pathname }} />;
  }
  if (status === "unavailable") {
    return <SessionUnavailableScreen onRetry={retryRestore} />;
  }

  return <AdminWorkspace key={admin?.id} />;
}

// Scope cached responses and late mutation callbacks to a single sign-in.
function AdminWorkspace() {
  const [client] = useState(() => new QueryClient({
    defaultOptions: {
      queries: { retry: 1, staleTime: 15_000, refetchOnWindowFocus: false },
      mutations: { retry: 0 },
    },
  }));
  return <QueryClientProvider client={client}><Outlet /></QueryClientProvider>;
}

export function AnonymousBoundary() {
  const { status, retryRestore } = useAuth();
  if (status === "restoring") {
    return <RestoringScreen />;
  }
  if (status === "unavailable") {
    return <SessionUnavailableScreen onRetry={retryRestore} />;
  }
  return status === "authenticated" ? <Navigate to="/dashboard" replace /> : <Outlet />;
}

function RestoringScreen() {
  return (
    <div className="flex min-h-screen items-center justify-center bg-background">
      <Spinner className="size-5" />
    </div>
  );
}

function SessionUnavailableScreen({ onRetry }: { onRetry: () => Promise<void> }) {
  const { t } = useTranslation();
  return (
    <div className="flex min-h-screen items-center justify-center bg-background px-6">
      <div className="max-w-sm text-center">
        <h1 className="text-lg font-medium">{t("auth.sessionUnavailable")}</h1>
        <p className="mt-2 text-sm text-muted-foreground">{t("auth.sessionUnavailableDescription")}</p>
        <Button size="sm" className="mt-5" onClick={() => void onRetry()}>{t("auth.retrySession")}</Button>
      </div>
    </div>
  );
}
