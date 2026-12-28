import type { Template } from "../api/types.ts";
import { paths } from "../router.ts";
import { Link } from "./Link.tsx";

interface Props {
  templates: Template[];
  disabled?: boolean;
  filtered: boolean;
  value: string | null;
  onChange: (id: string) => void;
  legend: string;
}

/** The registered templates as a set of choice cards, each at its current version. */
export function TemplatePicker({ templates, value, onChange, legend, disabled, filtered }: Props) {
  return (
    <fieldset className="field template-picker" disabled={disabled}>
      <legend className="field-label">
        <span className="field-title">{legend}</span>
        <span className="required" aria-label="required">
          ✱
        </span>
      </legend>
      {templates.length === 0 ? (
        filtered ? (
          <p className="muted">This host lacks the credentials for the registered templates.</p>
        ) : (
          <p className="muted">
            No registered templates. <Link href={paths.templates()}>Register a template</Link>.
          </p>
        )
      ) : null}
      <div className="template-cards" role="radiogroup">
        {templates.map((t) => (
          <label key={t.id} className={`template-card${value === t.id ? " is-selected" : ""}`}>
            <input
              type="radio"
              name="template"
              value={t.id}
              checked={value === t.id}
              onChange={() => onChange(t.id)}
            />
            <span className="template-name">{t.name}</span>
            <span className="template-id mono">{t.currentVersion}</span>
          </label>
        ))}
      </div>
    </fieldset>
  );
}
