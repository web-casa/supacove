// Framed screenshot figure used inside MDX docs pages. Matches the docs
// hairline/charcoal visual language in both light and dark themes.
export function DocShot({
  src,
  alt,
  caption,
  url = "https://backup.example.com",
}: {
  src: string;
  alt: string;
  caption?: string;
  url?: string;
}) {
  return (
    <figure className="sb-shot not-prose">
      <div className="sb-shot-frame">
        <div className="sb-shot-bar" aria-hidden>
          <span className="sb-shot-dots">
            <i />
            <i />
            <i />
          </span>
          <span className="sb-shot-url">{url}</span>
        </div>
        <img src={src} alt={alt} loading="lazy" decoding="async" />
      </div>
      {caption ? <figcaption className="sb-shot-cap">{caption}</figcaption> : null}
    </figure>
  );
}
