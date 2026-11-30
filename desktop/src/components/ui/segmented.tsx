// A row of mutually exclusive choices, such as a colour mode or a chart's range.
import { cn } from "../../lib/utils";

export function Segmented<T extends string>({ label, value, options, onChange, disabled }: { label: string; value: T; options: [T, string][]; onChange: (value: T) => void; disabled?: boolean }) {
  return (
    <div role="radiogroup" aria-label={label} className="inline-flex gap-0.5 rounded-lg bg-sunken p-0.5">
      {options.map(([key, name]) => (
        <button
          key={key}
          type="button"
          role="radio"
          aria-checked={value === key}
          disabled={disabled}
          onClick={() => onChange(key)}
          className={cn(
            "h-[26px] cursor-pointer rounded-md border-0 bg-transparent px-2.5 text-[12.5px] text-muted disabled:cursor-default",
            value === key && "bg-card font-semibold text-fg shadow-[0_1px_2px_rgba(0,0,0,.08),0_0_0_1px_var(--line)]",
          )}
        >
          {name}
        </button>
      ))}
    </div>
  );
}
