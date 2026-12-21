export function SiteFooter() {
  return (
    <footer className="flex min-h-10 shrink-0 flex-wrap items-center justify-end gap-1.5 px-5 text-right text-[11px] text-muted-foreground sm:px-6">
      <a className="transition-colors hover:text-foreground" href="https://github.com/ws4934/many2api" target="_blank" rel="noreferrer">Grok2API</a>
      <span>© 2026</span>
      <span aria-hidden="true">·</span>
      <span>Built by</span>
      <a className="transition-colors hover:text-foreground" href="https://blog.cheny.me/" target="_blank" rel="noreferrer">Chenyme</a>
    </footer>
  );
}
