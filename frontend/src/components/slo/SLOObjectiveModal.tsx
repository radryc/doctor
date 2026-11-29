import { useEffect, useState, type FormEvent } from "react";
import { X } from "lucide-react";
import { api } from "../../api/client";
import type { SLO } from "../../types/slo";
import "./sloObjectiveModal.css";

interface SLOObjectiveModalProps {
  slo: SLO | null;
  tenant: string;
  partition: string;
  onClose: () => void;
  onSaved: (slo: SLO) => void;
}

/**
 * SLOObjectiveModal edits the objective (and evaluation window) of an existing
 * SLO in place. It sends the full definition back so the SLI, burn policy,
 * labels, and discovery metadata of auto-created SLOs are preserved.
 */
export default function SLOObjectiveModal({
  slo,
  tenant,
  partition,
  onClose,
  onSaved,
}: SLOObjectiveModalProps) {
  const [objective, setObjective] = useState("99");
  const [windowSpec, setWindowSpec] = useState("672h");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    if (!slo) return;
    setObjective(String(slo.objective ?? 99));
    setWindowSpec(slo.window || "672h");
    setSaving(false);
    setError("");
  }, [slo]);

  useEffect(() => {
    if (!slo) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [slo, onClose]);

  if (!slo) return null;

  const submit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const nextObjective = Number(objective);
    if (!Number.isFinite(nextObjective) || nextObjective <= 0 || nextObjective >= 100) {
      setError("Objective must be greater than 0 and less than 100.");
      return;
    }
    const nextWindow = windowSpec.trim();
    if (!nextWindow) {
      setError("Window is required (for example 28d or 672h).");
      return;
    }
    setSaving(true);
    setError("");
    const params = new URLSearchParams({
      tenant: slo.tenant || tenant,
      partition: slo.partition || partition,
    });
    try {
      const updated = await api.updateSLO(
        slo.id,
        { ...slo, objective: nextObjective, window: nextWindow },
        params
      );
      onSaved(updated);
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to update SLO");
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="modal-backdrop" onClick={onClose}>
      <div
        className="modal slo-edit-modal"
        role="dialog"
        aria-modal="true"
        aria-label={`Edit objective for ${slo.name}`}
        onClick={(event) => event.stopPropagation()}
      >
        <div className="modal__header">
          <span>Edit SLO objective</span>
          <button type="button" onClick={onClose} title="Close (Esc)">
            <X size={16} />
          </button>
        </div>
        <div className="modal__body">
          <div className="slo-edit-modal__subject">
            <strong>{slo.name}</strong>
            <small>
              {slo.discovery?.source === "auto" ? "auto-created" : "user-defined"} ·{" "}
              {slo.sli.kind}
              {slo.sli.service ? ` · ${slo.sli.service}` : ""}
            </small>
          </div>
          <form className="slo-edit-form" onSubmit={submit}>
            <div className="slo-edit-form__row">
              <label>
                Objective %
                <input
                  type="number"
                  min="0.001"
                  max="99.999"
                  step="0.001"
                  value={objective}
                  onChange={(event) => setObjective(event.target.value)}
                  autoFocus
                />
              </label>
              <label>
                Window
                <input
                  value={windowSpec}
                  placeholder="28d or 672h"
                  onChange={(event) => setWindowSpec(event.target.value)}
                />
              </label>
            </div>
            {error && <div className="slo-edit-form__error">{error}</div>}
            <p className="slo-edit-form__hint">
              Burn-rate alerts are derived from the error budget, so they follow the
              new objective. Auto-created SLOs stay linked to their discovery source.
            </p>
            <div className="slo-edit-form__actions">
              <button type="button" className="slo-edit-btn" onClick={onClose}>
                Cancel
              </button>
              <button type="submit" className="slo-edit-btn slo-edit-btn--primary" disabled={saving}>
                {saving ? "Saving…" : "Save objective"}
              </button>
            </div>
          </form>
        </div>
      </div>
    </div>
  );
}
