import { useCallback, useEffect, useState } from "react";
import { Outlet, useLocation, useNavigate } from "react-router-dom";
import Sidebar from "./Sidebar";
import CommandPalette from "./CommandPalette";
import TopBar from "./TopBar";
import InspectorDrawer from "./InspectorDrawer";
import { TimeRangeProvider } from "../../context/TimeRangeContext";
import { RequestActivityProvider } from "../../context/RequestActivityContext";
import { InspectorProvider } from "../../context/InspectorContext";
import ErrorBoundary from "../ErrorBoundary";

const GO_ROUTES: Record<string, string> = {
  d: "/",
  b: "/dashboards",
  s: "/services",
  r: "/rules",
  t: "/traces",
  l: "/logs",
  m: "/metrics",
  f: "/fleet",
  p: "/probes",
  a: "/alerts",
};

function isTypingTarget(target: EventTarget | null): boolean {
  const element = target as HTMLElement | null;
  if (!element) return false;
  const tag = element.tagName;
  return (
    tag === "INPUT" ||
    tag === "TEXTAREA" ||
    tag === "SELECT" ||
    element.isContentEditable
  );
}

export default function AppLayout() {
  const navigate = useNavigate();
  const location = useLocation();
  const [paletteOpen, setPaletteOpen] = useState(false);
  const [sidebarOpen, setSidebarOpen] = useState(false);

  const closePalette = useCallback(() => setPaletteOpen(false), []);

  useEffect(() => {
    let lastG = 0;

    const onKeyDown = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k") {
        event.preventDefault();
        setPaletteOpen((open) => !open);
        return;
      }

      if (event.key === "Escape") {
        setPaletteOpen(false);
        return;
      }

      if (isTypingTarget(event.target)) return;

      if (event.key === "/") {
        event.preventDefault();
        setPaletteOpen(true);
        return;
      }

      if (event.key.toLowerCase() === "g") {
        lastG = Date.now();
        return;
      }

      if (Date.now() - lastG < 1200) {
        const route = GO_ROUTES[event.key.toLowerCase()];
        if (route) {
          event.preventDefault();
          lastG = 0;
          navigate(route);
        }
      }
    };

    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [navigate]);

  return (
    <TimeRangeProvider>
      <RequestActivityProvider>
        <InspectorProvider>
          <div className="app">
            <a className="s-skip-link" href="#main-content">
              Skip to content
            </a>
            <Sidebar onOpenPalette={() => setPaletteOpen(true)} mobileOpen={sidebarOpen} />
            {sidebarOpen && <div className="sidebar-backdrop" onClick={() => setSidebarOpen(false)} />}
            <main className="main" id="main-content">
              <TopBar onToggleSidebar={() => setSidebarOpen((open) => !open)} />
              <div className="main-view">
                <ErrorBoundary resetKey={location.pathname}>
                  <Outlet />
                </ErrorBoundary>
              </div>
            </main>
            <CommandPalette open={paletteOpen} onClose={closePalette} />
            <InspectorDrawer />
          </div>
        </InspectorProvider>
      </RequestActivityProvider>
    </TimeRangeProvider>
  );
}
