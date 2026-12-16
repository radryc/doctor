import { HashRouter, Routes, Route, Navigate } from "react-router-dom";
import AppLayout from "./components/layout/AppLayout";
import { ConfigProvider } from "./context/ConfigContext";
import DashboardPage from "./pages/DashboardPage";
import DashboardsPage from "./pages/DashboardsPage";
import ServicesPage from "./pages/ServicesPage";
import ProbesPage from "./pages/ProbesPage";
import FederationCatalogPage from "./pages/FederationCatalogPage";
import TracesPage from "./pages/TracesPage";
import LogsPage from "./pages/LogsPage";
import MetricsPage from "./pages/MetricsPage";
import SqlPage from "./pages/SqlPage";
import FleetDashboard from "./pages/FleetDashboard";
import RecordingRulesPage from "./pages/RecordingRulesPage";
import QuotaPage from "./pages/QuotaPage";
import CacheStatsPage from "./pages/CacheStatsPage";
import AlertsPage from "./pages/AlertsPage";
import OnCallPage from "./pages/OnCallPage";
import ErrorsPage from "./pages/ErrorsPage";
import BackupsPage from "./pages/BackupsPage";
import RUMPage from "./pages/RUMPage";
import ProfilesPage from "./pages/ProfilesPage";
import SLOsPage from "./pages/SLOsPage";
import SLODetailPage from "./pages/SLODetailPage";
import IncidentsPage from "./pages/IncidentsPage";
import IncidentDetailPage from "./pages/IncidentDetailPage";
import PartitionViewPage from "./pages/PartitionViewPage";
import PartitionAssetsPage from "./pages/PartitionAssetsPage";
import PartitionAssetsLegacyPage from "./pages/PartitionAssetsLegacyPage";
import AtlasPage from "./pages/AtlasPage";

export default function App() {
  return (
    <ConfigProvider>
      <HashRouter>
        <Routes>
          <Route element={<AppLayout />}>
            <Route path="/" element={<DashboardPage />} />
            <Route path="/dashboards" element={<DashboardsPage />} />
            <Route path="/dashboards/:id" element={<DashboardsPage />} />
            <Route path="/services" element={<ServicesPage />} />
            <Route path="/services/:name" element={<ServicesPage />} />
            <Route path="/federation" element={<FederationCatalogPage />} />
            <Route path="/probes" element={<ProbesPage />} />
            <Route path="/rules" element={<RecordingRulesPage />} />
            <Route path="/quota" element={<QuotaPage />} />
            <Route path="/cache" element={<CacheStatsPage />} />
            <Route path="/oncall" element={<OnCallPage />} />
            <Route path="/errors" element={<ErrorsPage />} />
            <Route path="/backups" element={<BackupsPage />} />
            <Route path="/rum" element={<RUMPage />} />
            <Route path="/profiles" element={<ProfilesPage />} />
            <Route path="/alerts" element={<AlertsPage />} />
            <Route path="/alerts/*" element={<AlertsPage />} />
            <Route path="/slos" element={<SLOsPage />} />
            <Route path="/slos/:id" element={<SLODetailPage />} />
            <Route path="/incidents" element={<IncidentsPage />} />
            <Route path="/incidents/:id" element={<IncidentDetailPage />} />
            <Route path="/traces" element={<TracesPage />} />
            <Route path="/logs" element={<LogsPage />} />
            <Route path="/metrics" element={<MetricsPage />} />
            <Route path="/sql" element={<SqlPage />} />
            <Route path="/fleet" element={<FleetDashboard />} />
            <Route path="/atlas" element={<AtlasPage />} />
            <Route path="/partition/:name" element={<PartitionViewPage />} />
            <Route path="/partition/:name/assets" element={<PartitionAssetsPage />} />
            <Route path="/partition/:name/telemetry" element={<PartitionAssetsLegacyPage />} />
            <Route path="*" element={<Navigate to="/" replace />} />
          </Route>
        </Routes>
      </HashRouter>
    </ConfigProvider>
  );
}
