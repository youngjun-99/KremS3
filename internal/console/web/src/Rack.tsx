import { Crate } from "./icons";

// Each shelf holds crates by [width, height], standing on the beam from left
// to right. null is the crate from the mark: it sits on the top, hot shelf.
const SHELVES: ([number, number] | null)[][] = [
  [[92, 60], [64, 84], null, [120, 52], [76, 76], [140, 64], [58, 88], [104, 56]],
  [[140, 72], [84, 52], [84, 88], [60, 60], [156, 80], [96, 48], [116, 84]],
  [[64, 88], [118, 64], [150, 84], [72, 56], [88, 88], [132, 60], [96, 76]],
  [[160, 80], [100, 88], [72, 64], [144, 72], [60, 88], [174, 56]],
];

const WIDTH = 880;
const PITCH = 132; // from one beam to the next
const GAP = 8;
const MARK = 96;

/** A storage rack; the one yellow crate is Kremer's. */
export function Rack() {
  return (
    <svg className="rack" viewBox={`0 0 ${WIDTH} ${PITCH * SHELVES.length + 16}`} aria-hidden="true" focusable="false">
      {[0, WIDTH - 8].map((x) => (
        <rect key={x} className="rack-frame" x={x} width="8" height={PITCH * SHELVES.length + 16} rx="1" />
      ))}
      {SHELVES.map((crates, row) => {
        const beam = PITCH * (row + 1);
        let x = 20;
        return (
          <g key={beam}>
            <rect className="rack-frame" x="8" y={beam} width={WIDTH - 16} height="6" />
            {crates.map((crate) => {
              const [w, h] = crate ?? [MARK, MARK];
              const left = x;
              x += w + GAP;
              return crate ? (
                <rect key={left} className="rack-crate" x={left} y={beam - h - 1} width={w} height={h} rx="3" />
              ) : (
                <g key={left} transform={`translate(${left} ${beam - h}) scale(${MARK / 64})`}>
                  <Crate />
                </g>
              );
            })}
          </g>
        );
      })}
    </svg>
  );
}
