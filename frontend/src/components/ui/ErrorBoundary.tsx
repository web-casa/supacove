import { Component, type ErrorInfo, type ReactNode } from "react";
import { getLang, translate } from "../../i18n/core";

interface Props {
  children: ReactNode;
}

interface State {
  error: Error | null;
}

/** Top-level render-error boundary so an unexpected crash shows a recovery card instead of a blank screen. */
export class ErrorBoundary extends Component<Props, State> {
  state: State = { error: null };

  static getDerivedStateFromError(error: Error): State {
    return { error };
  }

  componentDidCatch(error: Error, info: ErrorInfo): void {
    console.error("SupaCove UI error:", error, info.componentStack);
  }

  render() {
    if (!this.state.error) return this.props.children;
    const lang = getLang();
    return (
      <div className="splash">
        <div className="auth-card" role="alert">
          <h1>{translate(lang, "app.crash.title")}</h1>
          <p className="muted">{translate(lang, "app.crash.body")}</p>
          <p className="mono text-danger">{this.state.error.message}</p>
          <button
            type="button"
            className="btn btn-primary btn-block"
            onClick={() => window.location.reload()}
          >
            {translate(lang, "app.crash.reload")}
          </button>
        </div>
      </div>
    );
  }
}
