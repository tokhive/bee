// The dashboard's two charts, drawn as SVG: a bar per bucket for earnings and
// a line per kind of token. Hand-drawn rather than a chart library, which
// would add about 100 KB for two charts; colours come from the theme's
// --earn and --s1…--s4, so both modes follow.
import * as React from "react";
import { niceMax } from "../lib/stats";
import { cn } from "../lib/utils";

/** The width of an element, following it as the window resizes. */
function useWidth<T extends HTMLElement>(fallback: number): [React.RefObject<T | null>, number] {
  const ref = React.useRef<T>(null);
  const [width, setWidth] = React.useState(fallback);
  React.useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const measure = () => el.clientWidth > 0 && setWidth(el.clientWidth);
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(measure);
    observer.observe(el);
    return () => observer.disconnect();
  }, []);
  return [ref, width];
}

/**
 * Label every few buckets when there are too many to fit. `place` is what
 * the spacing counts from: by default from the latest bucket, so it is always
 * labelled; an hourly chart passes the hour, so midnight always is.
 */
function labelled(i: number, n: number, width: number, room: number, place?: (i: number) => number): boolean {
  const every = Math.max(1, Math.ceil((n * room) / Math.max(width, 1)));
  return (place ? place(i) : n - 1 - i) % every === 0;
}

function Tooltip({ x, width, children }: { x: number; width: number; children: React.ReactNode }) {
  const tipWidth = 200;
  const left = x + 12 + tipWidth > width ? Math.max(0, x - tipWidth - 12) : x + 12;
  return (
    <div role="tooltip" className="pointer-events-none absolute top-0 z-10 min-w-[150px] rounded-lg border border-line-strong bg-card px-2.5 py-2 text-xs shadow-[0_8px_24px_rgba(0,0,0,.14)]" style={{ left }}>
      {children}
    </div>
  );
}

export function TipRow({ swatch, label, value, dim, line }: { swatch?: string; label: string; value: string; dim?: boolean; line?: boolean }) {
  return (
    <div className={cn("flex items-center justify-between gap-3", dim && "opacity-45")}>
      <span className="flex items-center gap-1.5 text-fg2">
        {swatch && <i className={cn("inline-block flex-none", line ? "h-0.5 w-2.5 rounded-sm" : "size-2 rounded-sm")} style={{ background: swatch }} aria-hidden="true" />}
        {label}
      </span>
      <b className="font-semibold tabular-nums">{value}</b>
    </div>
  );
}

export type Bar = { at: string; value: number };

/**
 * One bar per bucket, all one colour: the colour means "earnings", not rank.
 * Only the highest and the latest bar carry their amount; hovering any bar
 * shows its date and amount. An empty bucket is a thin line, not a gap.
 */
export function BarChart({
  data,
  height = 180,
  label,
  axis,
  valueLabel,
  tickLabel,
  tickPlace,
  tooltip,
}: {
  data: Bar[];
  tickPlace?: (i: number) => number;
  height?: number;
  label: string;
  axis: (value: number) => string;
  valueLabel: (value: number) => string;
  tickLabel: (at: string) => string;
  tooltip: (bar: Bar) => React.ReactNode;
}) {
  const [ref, width] = useWidth<HTMLDivElement>(520);
  const [hover, setHover] = React.useState<number | null>(null);
  const pl = 44, pr = 8, pt = 22, pb = 22;
  const iw = Math.max(1, width - pl - pr), ih = height - pt - pb;
  const max = niceMax(Math.max(0, ...data.map((d) => d.value)));
  const n = data.length;
  const band = iw / Math.max(n, 1);
  const bw = Math.min(24, band * 0.62);
  const top = data.reduce((m, d, i) => (d.value > (data[m]?.value ?? 0) ? i : m), 0);
  const base = pt + ih;
  return (
    <div ref={ref} className="relative" onMouseLeave={() => setHover(null)}>
      <svg width="100%" height={height} viewBox={`0 0 ${width} ${height}`} role="img" aria-label={label} className="block overflow-visible">
        <g>
          {[0, 1, 2].map((i) => {
            const y = base - (ih * i) / 2;
            return (
              <g key={i}>
                <line x1={pl} x2={width - pr} y1={y} y2={y} stroke="var(--line)" strokeWidth={1} />
                <text x={pl - 6} y={y + 4} textAnchor="end" className="fill-faint text-[11px] tabular-nums">
                  {axis((max * i) / 2)}
                </text>
              </g>
            );
          })}
        </g>
        {data.map((d, i) => {
          const x = pl + band * i + (band - bw) / 2;
          const h = (d.value / max) * ih;
          const y = base - h;
          const r = Math.min(4, h);
          const fill = hover === i ? "var(--earn-hover)" : "var(--earn)";
          return (
            <g key={d.at}>
              {h > 0 ? (
                <path data-bar={d.at} d={`M${x},${base} V${y + r} Q${x},${y} ${x + r},${y} H${x + bw - r} Q${x + bw},${y} ${x + bw},${y + r} V${base} Z`} fill={fill} />
              ) : (
                <rect x={x} y={base - 1.5} width={bw} height={1.5} fill="var(--line-strong)" />
              )}
              {d.value > 0 && (i === top || i === n - 1) && (
                <text x={x + bw / 2} y={y - 6} textAnchor="middle" className="fill-fg2 text-[11.5px] font-semibold tabular-nums">
                  {valueLabel(d.value)}
                </text>
              )}
              {labelled(i, n, iw, 44, tickPlace) && (
                <text x={pl + band * i + band / 2} y={height - 4} textAnchor="middle" className="fill-faint text-[11px] tabular-nums">
                  {tickLabel(d.at)}
                </text>
              )}
              <rect x={pl + band * i} y={pt} width={band} height={ih} fill="transparent" onMouseEnter={() => setHover(i)} />
            </g>
          );
        })}
      </svg>
      {hover !== null && data[hover] && (
        <Tooltip x={pl + band * hover + band / 2} width={width}>
          {tooltip(data[hover])}
        </Tooltip>
      )}
    </div>
  );
}

export type LineSeries<K extends string> = { key: K; label: string; color: string; fill?: boolean };

/**
 * A 2px line per series on one shared axis, scaled to the series shown: the
 * legend can hide one, and the axis rescales to the rest. Hovering shows a
 * vertical line and every series' value at that bucket.
 */
export function LineChart<K extends string, P extends { at: string } & Record<K, number>>({
  data,
  series,
  hidden,
  height = 220,
  label,
  axis,
  tickLabel,
  tickPlace,
  tooltip,
}: {
  data: P[];
  tickPlace?: (i: number) => number;
  series: LineSeries<K>[];
  hidden: Set<K>;
  height?: number;
  label: string;
  axis: (value: number) => string;
  tickLabel: (point: P, i: number) => string;
  tooltip: (point: P) => React.ReactNode;
}) {
  const [ref, width] = useWidth<HTMLDivElement>(800);
  const [hover, setHover] = React.useState<number | null>(null);
  const shown = series.filter((s) => !hidden.has(s.key));
  const pl = 48, pr = 10, pt = 10, pb = 24;
  const iw = Math.max(1, width - pl - pr), ih = height - pt - pb;
  // At least 4, so four gridlines fall on whole numbers even with nothing to show.
  const max = niceMax(Math.max(4, ...data.flatMap((p) => shown.map((s) => p[s.key]))));
  const n = data.length;
  const X = (i: number) => pl + (n <= 1 ? iw / 2 : (iw * i) / (n - 1));
  const Y = (v: number) => pt + ih - (v / max) * ih;
  const base = pt + ih;
  const pick = (e: React.MouseEvent<SVGRectElement>) => {
    const box = e.currentTarget.getBoundingClientRect();
    const fraction = box.width > 0 ? (e.clientX - box.left) / box.width : 0;
    setHover(Math.min(n - 1, Math.max(0, Math.round(fraction * (n - 1)))));
  };
  return (
    <div ref={ref} className="relative">
      <svg width="100%" height={height} viewBox={`0 0 ${width} ${height}`} role="img" aria-label={label} className="block overflow-visible">
        {[0, 1, 2, 3, 4].map((i) => {
          const y = base - (ih * i) / 4;
          return (
            <g key={i}>
              <line x1={pl} x2={width - pr} y1={y} y2={y} stroke="var(--line)" strokeWidth={1} />
              <text x={pl - 6} y={y + 4} textAnchor="end" className="fill-faint text-[11px] tabular-nums">
                {axis((max * i) / 4)}
              </text>
            </g>
          );
        })}
        {data.map((p, i) =>
          labelled(i, n, iw, 52, tickPlace) ? (
            <text key={p.at} x={X(i)} y={height - 5} textAnchor="middle" className="fill-faint text-[11px] tabular-nums">
              {tickLabel(p, i)}
            </text>
          ) : null,
        )}
        {shown.map((s) => {
          const points = data.map((p, i) => `${X(i).toFixed(1)},${Y(p[s.key]).toFixed(1)}`);
          return (
            <g key={s.key} data-series={s.key}>
              {s.fill && n > 1 && <path d={`M${X(0)},${base} L${points.join(" L")} L${X(n - 1)},${base} Z`} fill={s.color} opacity={0.12} />}
              <polyline points={points.join(" ")} fill="none" stroke={s.color} strokeWidth={2} strokeLinejoin="round" strokeLinecap="round" />
            </g>
          );
        })}
        {hover !== null && data[hover] && (
          <g>
            <line x1={X(hover)} x2={X(hover)} y1={pt} y2={base} stroke="var(--line-strong)" strokeWidth={1} />
            {shown.map((s) => (
              <circle key={s.key} cx={X(hover)} cy={Y(data[hover][s.key])} r={4} fill={s.color} stroke="var(--card)" strokeWidth={2} />
            ))}
          </g>
        )}
        <rect x={pl} y={pt} width={iw} height={ih} fill="transparent" onMouseMove={pick} onMouseLeave={() => setHover(null)} />
      </svg>
      {hover !== null && data[hover] && (
        <Tooltip x={X(hover)} width={width}>
          {tooltip(data[hover])}
        </Tooltip>
      )}
    </div>
  );
}
