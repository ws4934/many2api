// Page helpers for the muse.ai web app. Every CDP call evaluates
// (<this file>).<name>(...args), so nothing lives in the page between calls
// except buffers and viewer state parked on window under random keys.
({
  bubbles() { return [...document.querySelectorAll('div[class*="hatch-chat-groupable-bubble"]')]; },
  isUser(b) { return /chat-user-bubble/.test(b.className || ''); },
  isAgent(b) { return /hatch-agent-bubble-bg/.test(b.className || ''); },
  lastUser() { const u = this.bubbles().filter((b) => this.isUser(b)); return u[u.length - 1] || null; },
  userCount() { return this.bubbles().filter((b) => this.isUser(b)).length; },
  // after reports whether node comes after ref in document order (true without ref).
  after(node, ref) { return !ref || !!(ref.compareDocumentPosition(node) & Node.DOCUMENT_POSITION_FOLLOWING); },
  visible(e) { return !!e && e.getClientRects().length > 0; },
  center(e) {
    if (!this.visible(e)) return null;
    const r = e.getBoundingClientRect();
    return { x: Math.round(r.x + r.width / 2), y: Math.round(r.y + r.height / 2) };
  },

  // state is ready, login, error or loading.
  state() {
    if (location.protocol === 'chrome-error:') return 'error';
    const body = document.body ? document.body.innerText || '' : '';
    const ta = this.composerTextarea();
    const nav = performance.getEntriesByType('navigation')[0];
    if (!ta && (location.hostname !== 'muse.ai' || !location.pathname.startsWith('/thread') || (nav && nav.responseStatus === 401))
      && /\blog ?in\b|\bsign ?in\b|登录|登入|ログイン/i.test(body)) return 'login';
    if (document.readyState !== 'complete' || !ta || ta.disabled || location.hostname !== 'muse.ai') return 'loading';
    const h = document.querySelector('[data-hatch-shell-hydration-state]');
    if (h && h.getAttribute('data-hatch-shell-hydration-state') !== 'hydrated') return 'loading';
    if (body.includes('Connecting...')) return 'loading';
    return 'ready';
  },

  // text joins the page's text nodes outside the side chat list and outside
  // chat bubbles (only agent bubbles when withUser), so replies and prompts
  // that talk about limits never look like a limit banner.
  text(withUser) {
    const skip = 'script,style,template,noscript,textarea,[data-testid="hatch-side-chats-panel-shell"]';
    const self = this;
    const w = document.createTreeWalker(document.body, NodeFilter.SHOW_ELEMENT | NodeFilter.SHOW_TEXT, {
      acceptNode(n) {
        if (n.nodeType === 3) return NodeFilter.FILTER_ACCEPT;
        if (n.matches(skip)) return NodeFilter.FILTER_REJECT;
        if (/hatch-chat-groupable-bubble/.test(n.className || '') && !(withUser && self.isUser(n))) return NodeFilter.FILTER_REJECT;
        return NodeFilter.FILTER_SKIP;
      },
    });
    let out = '';
    while (w.nextNode()) out += w.currentNode.nodeValue + ' ';
    return out;
  },

  // chat reports the Markdown of the agent bubbles after the latest user
  // bubble plus the composer flags.
  chat() {
    const ref = this.lastUser();
    const md = this.bubbles().filter((b) => this.isAgent(b) && this.after(b, ref)).map((b) => {
      const prose = [...b.querySelectorAll('[data-hatch-markdown-streaming]')]
        .filter((p) => !p.parentElement.closest('[data-hatch-markdown-streaming]'));
      return (prose.length ? prose : [b]).map((p) => this.md(p)).filter(Boolean).join('\n\n');
    }).filter(Boolean).join('\n\n');
    const banner = this.text(false);
    // Keep the window around a quota notice (including "past 7 days").
    // Go classifies the denial, not the HTTP number or arbitrary page text.
    const notice = banner.match(/\b(?:reached|hit|exceeded|exhausted|depleted|used up)\b|耗[尽盡]|用[完尽盡]|不足|已[达達满滿]|[达達]到上限/i);
    return {
      mediaLimit: notice ? banner.slice(Math.max(0, notice.index - 80), notice.index + 90) : '',
      md,
      path: location.pathname,
      stop: !!document.querySelector('[data-testid="hatch-composer-stop-button"],button[aria-label*="Stop" i],button[aria-label*="停止"]'),
      stuck: /Still sending|Delivery not confirmed|正在发送|未确认送达/i.test(this.text(true)),
      // Specific phrases only: a "you used 80% of your weekly limit" notice
      // must not take a working account out for the week.
      limit: /limit reached|(?:reached|hit|exceeded|used (?:up |all )?(?:of )?) ?(?:your|the) (?:\w+ ){0,2}(?:limit|quota)|out of (?:credits|tokens|usage)|额度不足|积分不足|达到上限|已达上限|额度已用完/i.test(banner),
    };
  },

  // md converts rendered streamdown HTML back to Markdown.
  md(root) {
    const BLOCK = /^(P|DIV|SECTION|ARTICLE|HEADER|FOOTER|MAIN|ASIDE|NAV|FIGURE|FIGCAPTION|DETAILS|SUMMARY|H[1-6]|UL|OL|LI|PRE|BLOCKQUOTE|TABLE|THEAD|TBODY|TFOOT|TR|HR|DL|DT|DD)$/;
    const SKIP = 'button,svg,script,style,template,noscript,input:not([type=checkbox]),.sr-only,[data-copy-exclude="true"],'
      + '[data-streamdown="code-block-header"],[data-streamdown="code-block-actions"],.katex-mathml';
    const fence = (s, min) => {
      let n = min;
      for (const m of s.match(/`+/g) || []) n = Math.max(n, m.length + 1);
      return '`'.repeat(n);
    };
    const wrap = (s, mark) => {
      const m = /^(\s*)([\s\S]*?)(\s*)$/.exec(s);
      return m[1] + mark + m[2] + mark + m[3];
    };
    const inline = (nodes) => {
      let s = '';
      for (const c of nodes) {
        if (c.nodeType === 3) { s += c.nodeValue.replace(/[ \t\n\r\f]+/g, ' '); continue; }
        if (c.nodeType !== 1 || c.matches(SKIP)) continue;
        const tag = c.tagName;
        const ds = c.getAttribute('data-streamdown') || '';
        if (tag === 'BR') { s += '\n'; continue; }
        if (tag === 'INPUT') { s += c.checked ? '[x] ' : '[ ] '; continue; }
        if (tag === 'IMG') {
          const src = c.getAttribute('src') || '';
          if (src && !src.startsWith('blob:')) s += '![' + (c.getAttribute('alt') || '') + '](' + src + ')';
          continue;
        }
        if (c.classList.contains('katex')) {
          const tex = c.querySelector('annotation[encoding="application/x-tex"]');
          const mark = c.closest('.katex-display') ? '$$' : '$';
          s += tex ? mark + tex.textContent + mark : c.textContent;
          continue;
        }
        if (tag === 'CODE') {
          const t = c.textContent;
          const f = fence(t, 1);
          const pad = /^`|`$/.test(t) ? ' ' : '';
          s += f + pad + t + pad + f;
          continue;
        }
        const inner = inline(c.childNodes);
        if (!inner.trim()) { s += inner; continue; }
        if (tag === 'STRONG' || tag === 'B' || ds === 'strong') s += wrap(inner, '**');
        else if (tag === 'EM' || tag === 'I' || ds === 'emphasis') s += wrap(inner, '*');
        else if (tag === 'DEL' || tag === 'S' || ds === 'strikethrough') s += wrap(inner, '~~');
        else if (tag === 'A' && c.getAttribute('href')) s += '[' + inner.trim() + '](' + c.getAttribute('href') + ')';
        else s += inner;
      }
      return s;
    };
    const isBlock = (c) => c.nodeType === 1 && (BLOCK.test(c.tagName) || c.getAttribute('data-streamdown') === 'code-block');
    // block renders a container: inline runs become paragraphs, block
    // children render on their own, all separated by blank lines.
    const block = (el) => {
      const parts = [];
      let run = [];
      const flush = () => {
        const t = inline(run).replace(/ *\n */g, '\n').trim();
        if (t) parts.push(t);
        run = [];
      };
      for (const c of el.childNodes) {
        if (c.nodeType === 1 && c.matches(SKIP)) continue;
        if (isBlock(c)) {
          flush();
          const t = render(c);
          if (t) parts.push(t);
        } else run.push(c);
      }
      flush();
      return parts.join(el.tagName === 'LI' ? '\n' : '\n\n');
    };
    const render = (el) => {
      const tag = el.tagName;
      if (tag === 'PRE' || el.getAttribute('data-streamdown') === 'code-block') {
        const pre = tag === 'PRE' ? el : el.querySelector('pre');
        if (!pre) return '';
        const code = pre.querySelector('code') || pre;
        const lines = code.querySelectorAll(':scope > span.block');
        const text = (lines.length ? [...lines].map((l) => l.textContent).join('\n') : code.textContent).replace(/\n$/, '');
        const holder = el.closest('[data-language]');
        const lang = (holder && holder.getAttribute('data-language')) || ((code.className || '').match(/language-(\S+)/) || [])[1] || '';
        const f = fence(text, 3);
        return f + lang + '\n' + text + '\n' + f;
      }
      const h = /^H([1-6])$/.exec(tag);
      if (h) return '#'.repeat(Number(h[1])) + ' ' + inline(el.childNodes).replace(/\s+/g, ' ').trim();
      if (tag === 'UL' || tag === 'OL') {
        let n = parseInt(el.getAttribute('start') || '1', 10) || 1;
        const items = [];
        for (const li of el.children) {
          if (li.tagName !== 'LI') continue;
          const marker = tag === 'OL' ? (n++) + '. ' : '- ';
          items.push(marker + block(li).replace(/\n(?=.)/g, '\n' + ' '.repeat(marker.length)));
        }
        return items.join('\n');
      }
      if (tag === 'BLOCKQUOTE') return block(el).split('\n').map((l) => (l ? '> ' + l : '>')).join('\n');
      if (tag === 'TABLE') {
        const rows = [...el.querySelectorAll('tr')].map((tr) => [...tr.children]
          .map((td) => inline(td.childNodes).replace(/\s+/g, ' ').trim().replace(/\|/g, '\\|')));
        if (!rows.length) return '';
        const width = Math.max(...rows.map((r) => r.length));
        const line = (r) => '| ' + Array.from({ length: width }, (_, i) => r[i] || '').join(' | ') + ' |';
        return [line(rows[0]), line(Array(width).fill('---')), ...rows.slice(1).map(line)].join('\n');
      }
      if (tag === 'HR') return '---';
      return block(el);
    };
    return render(root).trim();
  },

  composerTextarea() {
    const eligible = (e) => e?.matches('textarea') && this.visible(e)
      && getComputedStyle(e).visibility === 'visible'
      && !e.closest('aside,nav,[role=navigation],[inert],[data-testid="hatch-side-chats-panel-shell"],div[class*="hatch-chat-groupable-bubble"]');
    return eligible(document.activeElement) ? document.activeElement : [...document.querySelectorAll('textarea')].find(eligible);
  },
  setPrompt(text) {
    const ta = this.composerTextarea();
    if (!ta) return false;
    ta.focus();
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set.call(ta, text);
    ta.dispatchEvent(new Event('input', { bubbles: true }));
    return ta.value === text;
  },
  // clickSend clicks Send once React has enabled it.
  clickSend(expectedAttachments) {
    // React can still replace or remove previews after the initial upload check.
    if (expectedAttachments !== undefined && this.attachmentCount() !== expectedAttachments) return false;
    const label = /^(send( message)?|发送(消息)?|發送(訊息)?|傳送(訊息)?|送出)$/i;
    const testId = /^(hatch-composer-send-button|composer-send-button|send-button)$/i;
    const [b] = this.composerElements('button,[role=button]', (e) => this.visible(e)
      && getComputedStyle(e).visibility === 'visible'
      && !e.closest('aside,nav,[role=navigation],[data-testid="hatch-side-chats-panel-shell"]')
      && (testId.test(e.dataset.testid || '') || label.test((e.getAttribute('aria-label') || '').trim()) || label.test(e.innerText.trim())), true);
    if (!b || b.matches(':disabled,[aria-disabled="true"]') || b.closest('[inert]')) return false;
    b.click();
    return true;
  },
  sent(users) {
    const ta = this.composerTextarea();
    return this.userCount() > users || (!!ta && ta.value === '');
  },

  // Old composers used a form; newer ones put the textarea and attachments
  // in sibling divs. Never fall back to the whole page (history has inputs too).
  composerRoots(forSend) {
    const ta = this.composerTextarea();
    if (!ta) return [];
    const form = ta.closest('form');
    if (form) return [form];
    const roots = [];
    for (let el = ta.parentElement; el && el !== document.body; el = el.parentElement) {
      roots.push(el);
      if (forSend ? el.matches('section,main,[role=main]') : roots.length === 4) break;
    }
    return roots;
  },
  composerElements(selector, accept = () => true, forSend = false) {
    for (const root of this.composerRoots(forSend)) {
      const elements = [...root.querySelectorAll(selector)].filter((e) =>
        accept(e) && !e.closest('div[class*="hatch-chat-groupable-bubble"],div[class*="chat-user-bubble"],div[class*="group/msg"]'));
      if (elements.length) return elements;
    }
    return [];
  },
  removeButtons() {
    return this.composerElements('button[aria-label]', (b) => /remove\s*attachment|移除附件|删除附件/i.test(b.getAttribute('aria-label')));
  },
  clearAttachments() { const b = this.removeButtons(); b.forEach((x) => x.click()); return b.length; },
  // attachmentCount is -1 while a file is still processing (its preview sits
  // in a role=status wrapper and Send stays disabled).
  attachmentCount() { return this.composerElements('[role=status] :is(img,video,audio)').length ? -1 : this.removeButtons().length; },
  putChunk(key, b64) {
    let u;
    if (Uint8Array.fromBase64) u = Uint8Array.fromBase64(b64);
    else {
      const bin = atob(b64);
      u = new Uint8Array(bin.length);
      for (let i = 0; i < bin.length; i++) u[i] = bin.charCodeAt(i);
    }
    (window[key] = window[key] || []).push(u);
    return true;
  },
  // attach puts the parked files into the composer's file input.
  attach(files) {
    const input = this.composerElements('input[type=file]')[0];
    if (!input) return 'no file input';
    const dt = new DataTransfer();
    for (const f of files) {
      dt.items.add(new File(window[f.key] || [], f.name, { type: f.type }));
      delete window[f.key];
    }
    input.files = dt.files;
    input.dispatchEvent(new Event('change', { bubbles: true }));
    return '';
  },

  videoSrc(v) {
    return v.currentSrc || v.src || v.querySelector('source[src]')?.src || '';
  },
  sources() {
    return [...document.querySelectorAll('[data-testid^="hatch-chat-attachment-presentation-"] :is(img,video)')]
      .map(m => m.tagName === 'VIDEO' ? this.videoSrc(m) : m.currentSrc || m.src).filter(Boolean);
  },
  resultCards(kind) {
    const ref = this.lastUser();
    return [...document.querySelectorAll('[data-testid^="hatch-chat-attachment-presentation-"]')].filter(a => {
      if (!this.after(a, ref) || a.closest('form,aside,[data-testid="hatch-side-chats-panel-shell"],[class*="chat-user-bubble"],[role=dialog],[aria-modal=true],dialog')) return false;
      const video = a.matches('[data-hatch-video-wrapper]') || a.querySelector('[data-hatch-video-wrapper],video');
      return video ? kind === 'video' : a.dataset.testid === 'hatch-chat-attachment-presentation-' + kind;
    });
  },
  videoPoster(card) {
    const wrapper = card.querySelector('[data-hatch-video-wrapper]') || card;
    return wrapper.matches('img') ? wrapper : wrapper.querySelector('img');
  },
  // Look only at results of the latest turn. Some videos mount on scroll;
  // others never mount in chat, even after generation finishes.
  media(kind, baseline) {
    const all = this.resultCards(kind);
    if (all.length) all[all.length - 1].scrollIntoView({ block: 'center' });
    let ready = null;
    let poster = '';
    let pending = 0;
    for (const a of all) {
      let src = '';
      let w = 0;
      let h = 0;
      if (kind === 'image') {
        const i = a.querySelector('img');
        if (i && i.complete && i.naturalWidth > 0) { src = i.currentSrc || i.src; w = i.naturalWidth; h = i.naturalHeight; }
      } else {
        // Never wait for metadata: the headless shell cannot decode H.264.
        const v = a.querySelector('video');
        if (v) { src = this.videoSrc(v); w = v.videoWidth; h = v.videoHeight; }
        if (!src) {
          const img = this.videoPoster(a);
          const preview = img && (img.currentSrc || img.src);
          if (preview && baseline.includes(preview)) continue;
          if (preview) { poster = preview; ready = null; }
        }
      }
      if (src && baseline.includes(src)) continue;
      if (src) { ready = { src, w, h }; poster = ''; }
      else pending++;
    }
    return Object.assign(this.chat(), { ready, pending, poster });
  },
  // Only a new viewer opened by the exact result may supply the original.
  openViewer(src, key, kind = 'image') {
    const img = this.resultCards(kind).flatMap(a => kind === 'video' ? [this.videoPoster(a)] : [...a.querySelectorAll('img')])
      .findLast(i => i && (i.currentSrc || i.src) === src && this.visible(i));
    const button = img?.closest('button,[role=button]');
    if (!button || !img.closest('[data-testid^="hatch-chat-attachment-presentation-"]').contains(button)
      || button.matches(':disabled,[aria-disabled=true]') || button.closest('[inert]') || getComputedStyle(button).visibility !== 'visible') return false;
    const selector = '[role=dialog],[aria-modal=true],dialog[open],[data-testid*="' + kind + '-viewer"]';
    const existing = kind === 'video' ? [...document.querySelectorAll('video')].map(v => this.videoSrc(v))
      : [...document.images].map(i => i.currentSrc || i.src);
    window[key] = {
      selector,
      previous: new Set([...document.querySelectorAll(selector)].filter(e => this.visible(e))),
      existing: new Set([...existing, src]),
    };
    button.click();
    return true;
  },
  currentViewer(state) {
    if (!state.viewer?.isConnected) {
      state.viewer = [...document.querySelectorAll(state.selector)].find(e => this.visible(e) && !state.previous.has(e));
    }
    return state.viewer;
  },
  viewerVideo(key, baseline) {
    const state = window[key];
    const viewer = this.currentViewer(state);
    if (!viewer) return null;
    let best = null;
    for (const v of viewer.querySelectorAll('video')) {
      const src = this.videoSrc(v);
      if (!src || state.existing.has(src) || baseline.includes(src) || !this.visible(v)
        || getComputedStyle(v).visibility !== 'visible' || v.closest('aside,[data-testid^="hatch-chat-attachment-presentation-"]')) continue;
      if (best && best.src !== src) return null;
      best = { src, w: v.videoWidth, h: v.videoHeight };
    }
    return best;
  },
  viewerImage(key, w, h) {
    const state = window[key];
    const viewer = this.currentViewer(state);
    if (!viewer) return null;
    let best = null;
    for (const img of viewer.querySelectorAll('img')) {
      const url = img.currentSrc || img.src;
      const width = img.naturalWidth, height = img.naturalHeight;
      if (!img.complete || !this.visible(img) || getComputedStyle(img).visibility !== 'visible'
        || !url || state.existing.has(url) || width <= w || height <= h) continue;
      // Exclude unrelated artwork, avatars and the filmstrip of other results.
      if (Math.abs(width * h / (height * w) - 1) > 0.03 || img.closest('[data-testid^="hatch-chat-attachment-presentation-"]')) continue;
      if (best && best.src !== url) return null; // ambiguous gallery, keep the known preview
      best = { src: url, w: width, h: height };
    }
    return best;
  },
  closeViewer(key) {
    const viewer = window[key]?.viewer;
    delete window[key];
    if (viewer?.isConnected) {
      for (const type of ['keydown', 'keyup']) viewer.dispatchEvent(new KeyboardEvent(type, { key: 'Escape', code: 'Escape', bubbles: true, cancelable: true }));
    }
  },
  async grab(src, key, limit) {
    const r = await fetch(src);
    if (!r.ok || Number(r.headers.get('Content-Length')) > limit) {
      await r.body?.cancel();
      return { error: r.ok ? 'media too large' : 'HTTP ' + r.status };
    }
    // Keep a Blob handle, not a second full-length ArrayBuffer in the JS heap.
    const b = await r.blob();
    if (b.size > limit) return { error: 'media too large' };
    window[key] = b;
    return { size: b.size, type: b.type };
  },
  async chunk(key, off, n) {
    const part = window[key].slice(off, off + n);
    if (Uint8Array.prototype.toBase64) return new Uint8Array(await part.arrayBuffer()).toBase64();
    // Older Chromium also has a native Base64 encoder via FileReader.
    return new Promise((resolve, reject) => {
      const reader = new FileReader();
      reader.onload = () => resolve(reader.result.slice(reader.result.indexOf(',') + 1));
      reader.onerror = () => reject(reader.error);
      reader.readAsDataURL(part);
    });
  },
  drop(key) { delete window[key]; return true; },

  dockMore() { return this.center(document.querySelector('[data-testid="hatch-dock-more"]')); },
  menuOpen() { return [...document.querySelectorAll('[role=menu]')].some((e) => this.visible(e)); },
  settingsItem() {
    return this.center([...document.querySelectorAll('[role=menuitem]')]
      .find((e) => this.visible(e) && /^(Settings|設定|设置)/.test((e.textContent || '').trim())));
  },
  dialogText() {
    const d = [...document.querySelectorAll('[role=dialog],[aria-modal=true]')].find((e) => this.visible(e));
    return d ? d.innerText || '' : '';
  },
  // subscription calls the app's fetchSubscriptionAction server action, which
  // the Settings dialog uses for its Usage row. The dialog does not always
  // render that row, but the action still answers. Its ID changes with every
  // muse.ai deploy, so it is read from the loaded chunks; the one holding it
  // loads with the dialog.
  async subscription() {
    const urls = [...new Set(performance.getEntriesByType('resource').map((e) => e.name)
      .filter((u) => /\/_next\/static\/chunks\/[^?]+\.js/.test(u)))];
    let id = null;
    for (const u of urls) {
      try {
        const m = (await (await fetch(u)).text()).match(/createServerReference\)\("([0-9a-f]{40,})",[^)]*?"fetchSubscriptionAction"\)/);
        if (m) { id = m[1]; break; }
      } catch (e) { /* skip unreadable chunks */ }
    }
    if (!id) return { error: 'fetchSubscriptionAction not loaded' };
    const r = await fetch(location.pathname, {
      method: 'POST',
      headers: { 'Next-Action': id, Accept: 'text/x-component', 'Content-Type': 'text/plain;charset=UTF-8' },
      body: JSON.stringify([{ includeAgreement: true }]),
    });
    if (!r.ok) return { error: 'HTTP ' + r.status };
    // The RSC reply is one JSON value per line: "1:{...}" holds the result.
    for (const line of (await r.text()).split('\n')) {
      const m = line.match(/^1:(.*)$/);
      if (!m) continue;
      const v = JSON.parse(m[1]);
      const u = v && v.subscription && v.subscription.usage;
      if (!v.success || !u || typeof u.percentUsed !== 'number') return { error: 'no usage in the reply' };
      return { used: u.percentUsed, resetsAt: u.resetsAt || 0, plan: v.subscription.usageRowLabel || (v.subscription.tier && v.subscription.tier.name) || '' };
    }
    return { error: 'unexpected reply' };
  },
})
