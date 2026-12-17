import { Component, type ErrorInfo, type ReactNode } from "react";

interface ErrorBoundaryProps {
  children: ReactNode;
  resetKey?: string;
}

interface ErrorBoundaryState {
  error: Error | null;
}

/**
 * Keeps a single failing view from unmounting the whole console shell.
 * Navigating to another route (resetKey change) clears the error state.
 */
export default class ErrorBoundary extends Component<ErrorBoundaryProps, ErrorBoundaryState> {
  state: ErrorBoundaryState = { error: null };

  static getDerivedStateFromError(error: Error): ErrorBoundaryState {
    return { error };
  }

  componentDidCatch(error: Error, info: ErrorInfo) {
    console.error("View crashed:", error, info.componentStack);
  }

  componentDidUpdate(prevProps: ErrorBoundaryProps) {
    if (this.state.error && prevProps.resetKey !== this.props.resetKey) {
      this.setState({ error: null });
    }
  }

  render() {
    if (!this.state.error) return this.props.children;
    return (
      <div
        role="alert"
        style={{
          margin: "24px",
          padding: "24px",
          border: "1px solid var(--ui-border, var(--strata-border))",
          borderRadius: "10px",
          background: "var(--ui-surface, var(--strata-surface))",
          color: "var(--ui-text, var(--strata-text))",
          maxWidth: "640px",
        }}
      >
        <h2 style={{ fontSize: "16px", fontWeight: 700, marginBottom: "8px" }}>
          This view failed to render
        </h2>
        <p style={{ fontSize: "13px", opacity: 0.78, marginBottom: "16px" }}>
          {this.state.error.message || "Unexpected error while rendering this page."}
        </p>
        <div style={{ display: "flex", gap: "8px", flexWrap: "wrap" }}>
          <button
            type="button"
            className="s-btn s-btn-primary"
            onClick={() => this.setState({ error: null })}
          >
            Try again
          </button>
          <a className="s-btn s-btn-secondary" href="#/">
            Back to overview
          </a>
        </div>
      </div>
    );
  }
}
