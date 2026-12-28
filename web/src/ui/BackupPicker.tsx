import type { BackupRepository } from "../api/types.ts";
import { paths } from "../router.ts";
import { Link } from "./Link.tsx";

interface Props {
  repositories: BackupRepository[];
  disabled?: boolean;
  filtered: boolean;
  value: string | null;
  onChange: (id: string) => void;
}

/**
 * The backup repositories this host can use, as choice cards.
 */
export function BackupPicker({ repositories, value, onChange, disabled, filtered }: Props) {
  return (
    <fieldset className="field template-picker" disabled={disabled}>
      <legend className="field-label">
        <span className="field-title">Backup repository</span>
        <span className="required" aria-label="required">
          ✱
        </span>
      </legend>
      <p className="field-description">
        Every backup of the workspace goes to a branch named after it in this repository.
      </p>
      {repositories.length === 0 ? (
        filtered ? (
          <p className="muted">
            This host lacks the credentials for the registered backup repositories.
          </p>
        ) : (
          <p className="muted">
            No registered backup repositories.{" "}
            <Link href={paths.backups()}>Register a backup repository</Link>.
          </p>
        )
      ) : null}
      <div className="template-cards" role="radiogroup">
        {repositories.map((r) => (
          <label key={r.id} className={`template-card${value === r.id ? " is-selected" : ""}`}>
            <input
              type="radio"
              name="backup-repository"
              value={r.id}
              checked={value === r.id}
              onChange={() => onChange(r.id)}
            />
            <span className="template-name">{r.name}</span>
            <span className="template-id mono backup-url" title={r.url}>
              {r.url}
            </span>
          </label>
        ))}
      </div>
    </fieldset>
  );
}
