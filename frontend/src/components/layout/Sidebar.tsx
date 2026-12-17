import { NavLink } from "react-router-dom";
import {
  Command, ListChecks, FileText, BarChart3, GitBranch,
  LayoutDashboard, Search, Layers, Activity, Cpu, Cloud, Bell, Database, Gauge, AlertTriangle, Target, Zap, CalendarClock, Bug, DatabaseBackup, MonitorSmartphone, Flame,
} from "lucide-react";
import { useConfig } from "../../context/ConfigContext";

const NAV_GROUPS = [
  {
    label: "Observe",
    items: [
      { to: "/", label: "Overview", icon: LayoutDashboard, end: true },
      { to: "/rum", label: "RUM", icon: MonitorSmartphone, end: false },
      { to: "/errors", label: "Errors", icon: Bug, end: false },
      { to: "/traces", label: "Traces", icon: GitBranch, end: false },
      { to: "/logs", label: "Logs", icon: FileText, end: false },
      { to: "/metrics", label: "Metrics", icon: BarChart3, end: false },
      { to: "/profiles", label: "Profiles", icon: Flame, end: false },
      { to: "/dashboards", label: "Dashboards", icon: Layers, end: false },
      { to: "/services", label: "APM Services", icon: Activity, end: false },
    ],
  },
  {
    label: "Act",
    items: [
      { to: "/oncall", label: "On-call", icon: CalendarClock, end: false },
      { to: "/incidents", label: "Incidents", icon: AlertTriangle, end: false },
      { to: "/alerts", label: "Alerts", icon: Bell, end: false },
      { to: "/slos", label: "SLOs", icon: Target, end: false },
      { to: "/probes", label: "Synthetics", icon: Cpu, end: false },
    ],
  },
  {
    label: "Data & control",
    items: [
      { to: "/backups", label: "Backups", icon: DatabaseBackup, end: false },
      { to: "/atlas", label: "Atlas Capacity", icon: Cloud, end: false },
      { to: "/federation", label: "Federation", icon: Cloud, end: false },
      { to: "/quota", label: "Quotas", icon: Gauge, end: false },
      { to: "/rules", label: "Recording Rules", icon: ListChecks, end: false },
      { to: "/cache", label: "Cache", icon: Zap, end: false },
      { to: "/sql", label: "SQL", icon: Database, end: false },
      { to: "/fleet", label: "Fleet", icon: Search, end: false },
    ],
  },
] as const;

interface SidebarProps {
  onOpenPalette: () => void;
  mobileOpen?: boolean;
}

export default function Sidebar({ onOpenPalette, mobileOpen = false }: SidebarProps) {
  const { config } = useConfig();

  return (
    <aside className={`sidebar${mobileOpen ? " is-open" : ""}`}>
      <div className="brand">
        <div className="brand__mark">
          <img src="/doctor.png" alt="Doctor" style={{ height: "2rem", width: "auto" }} />
        </div>
        <div className="brand__text">
          <strong>Doctor</strong>
          <span>Telemetry triage</span>
        </div>
      </div>

      <button className="command-trigger" type="button" onClick={onOpenPalette}>
        <Command size={14} aria-hidden="true" />
        <span>Quick jump</span>
        <kbd>⌘K</kbd>
      </button>

      <nav className="tab-nav" aria-label="Doctor sections">
        {NAV_GROUPS.map((group) => (
          <div className="nav-group" key={group.label}>
            <div className="nav-group__label">{group.label}</div>
            {group.items.map(({ to, label, icon: Icon, end }) => (
              <NavLink
                key={to}
                to={to}
                end={end}
                className={({ isActive }) =>
                  "tab-link" + (isActive ? " is-active" : "")
                }
              >
                <Icon className="w-4 h-4" />
                {label}
              </NavLink>
            ))}
          </div>
        ))}
      </nav>

      <div className="sidebar-footer">
        <div className="sidebar-meta">
          <span>Tenant</span>
          <strong>{config.default_tenant || "default"}</strong>
        </div>
        {config.guardian_url && (
          <a href={config.guardian_url} target="_blank" rel="noreferrer">
            Guardian UI
          </a>
        )}
      </div>
    </aside>
  );
}
