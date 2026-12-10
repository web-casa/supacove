"use client";

import { useState } from "react";

export interface ConsoleTab {
  readonly id: string;
  readonly label: string;
  readonly caption: string;
  readonly url: string;
  readonly src: string;
  readonly alt: string;
}

/** Interactive tabbed screenshot showcase on the landing page. */
export function ConsolePreview({ tabs }: { tabs: readonly ConsoleTab[] }) {
  const [active, setActive] = useState(0);
  const current = tabs[active] ?? tabs[0];

  return (
    <div className="cp-wrap lp-reveal">
      <div className="cp-tabs" role="tablist">
        {tabs.map((tab, i) => (
          <button
            key={tab.id}
            type="button"
            role="tab"
            aria-selected={i === active}
            className="cp-tab"
            data-active={i === active || undefined}
            onClick={() => setActive(i)}
          >
            <span className="cp-tab-num">0{i + 1}</span>
            <span>{tab.label}</span>
          </button>
        ))}
      </div>

      <figure className="sb-shot cp-stage">
        <div className="sb-shot-frame">
          <div className="sb-shot-bar" aria-hidden>
            <span className="sb-shot-dots">
              <i />
              <i />
              <i />
            </span>
            <span className="sb-shot-url">{current.url}</span>
          </div>
          <img
            key={current.src}
            src={current.src}
            alt={current.alt}
            loading="eager"
            decoding="async"
          />
        </div>
        <figcaption className="sb-shot-cap">{current.caption}</figcaption>
      </figure>
    </div>
  );
}
