import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import * as wails from '@wailsio/runtime'
import { client } from '../api/client'
import type { MessageDTO } from '../api/types'

// openExternal opens a URL in the user's system browser. In Wails desktop we
// route through the runtime's Browser API (which calls xdg-open / open / start
// on the host); in browser-mode we fall back to window.open in a new tab.
//
// Both branches are best-effort. Wails Browser.OpenURL returns a Promise; we
// log rejections so a misconfigured runtime is visible in DevTools instead of
// silently swallowing the click. Falling through to window.open from the
// catch covers the case where the runtime hasn't finished booting (e.g.
// during the very first render after window create).
function openExternal(url: string) {
  const isWails = typeof window !== 'undefined' && window.location.protocol === 'wails:'
  if (isWails) {
    try {
      const p = wails.Browser?.OpenURL(url)
      if (p && typeof p.catch === 'function') {
        p.catch((err: unknown) => {
          console.warn('Browser.OpenURL failed; falling back to window.open', err)
          window.open(url, '_blank', 'noopener,noreferrer')
        })
      }
      return
    } catch (err) {
      console.warn('Browser.OpenURL threw; falling back to window.open', err)
    }
  }
  window.open(url, '_blank', 'noopener,noreferrer')
}

// blockedImagesCSS: hide every <img> still carrying the data-spk-original-src
// placeholder so the layout collapses around them — a 600px-tall hero banner
// from a marketing template no longer leaves an empty white box dominating
// the message. After "Show remote content" the attribute is stripped on the
// server (see UnblockRemote) and the rule no longer matches, so the real
// images appear inline. Both adapted and original CSS include this so the
// gating is uniform regardless of theme. `display:none` (rather than
// visibility:hidden) is what removes the box from layout.
const blockedImagesCSS = `img[data-spk-original-src]{display:none !important}`

const FIT_STAGE_ATTR = 'stage'
const FIT_CONTENT_ATTR = 'content'

// fitLayoutCSS: isolates email content inside a padding-free stage/content
// pair so fitMessageDocument can measure true natural width (without browser
// differences around scrollWidth + right padding), widen the content container
// for symmetric centering, and scale it down only when it genuinely overflows.
// `display: flow-root` keeps child margins and floats inside the content box so
// scaled height never truncates the bottom of the email.
const fitLayoutCSS = `
  html{margin:0;padding:0;overflow:hidden}
  [data-spk-fit="${FIT_STAGE_ATTR}"]{width:100%}
  [data-spk-fit="${FIT_CONTENT_ATTR}"]{display:flow-root;width:100%}
`

// adaptedCSS: outer scaffolding for the dark-mode iframe. Per-element bg/fg
// rewriting is done at runtime (see adaptDarkTheme below) — that catches
// arbitrary inline colors that no CSS rule could enumerate. The CSS here
// only sets the canvas defaults and link/divider colors; everything else is
// resolved against computedStyle of each element after iframe load.
const adaptedCSS = `
  :root{color-scheme:dark}
  ${fitLayoutCSS}
  html,body{background:#0b0d11 !important;color:#e6eaf2 !important}
  body{margin:0;padding:14px 20px;box-sizing:border-box;font-family:system-ui,-apple-system,Segoe UI,Roboto,sans-serif;font-size:13px;line-height:1.55;overflow-wrap:break-word}
  hr{border-color:#2a3342 !important}
  a,a *{color:#7e9cde !important}
  img{max-width:100%;height:auto}
  ${blockedImagesCSS}
`

const RGB_RE = /^rgba?\(\s*(\d+(?:\.\d+)?)\s*,\s*(\d+(?:\.\d+)?)\s*,\s*(\d+(?:\.\d+)?)\s*(?:,\s*([\d.]+))?\s*\)$/

function parseRGB(s: string): { r: number; g: number; b: number; a: number } | null {
  const m = s.match(RGB_RE)
  if (!m) return null
  return { r: +m[1], g: +m[2], b: +m[3], a: m[4] != null ? +m[4] : 1 }
}

function luma(c: { r: number; g: number; b: number }): number {
  return (0.2126 * c.r + 0.7152 * c.g + 0.0722 * c.b) / 255
}

// adaptDarkTheme walks every element of the iframe document and:
//  - replaces light backgrounds (luma > 0.78) with transparent so the
//    page's dark canvas shows through, while leaving colored badges alone;
//  - lifts near-black text (luma < 0.30) to a readable off-white, so
//    emails that hard-code dark-on-white in inline styles render legibly
//    on a dark surface.
// Specific decorative colors (red errors, green success, blue links) sit
// in the middle band and pass through untouched.
function adaptDarkTheme(doc: Document) {
  const win = doc.defaultView
  if (!win) return
  for (const el of doc.querySelectorAll<HTMLElement>('*')) {
    const cs = win.getComputedStyle(el)
    const bg = parseRGB(cs.backgroundColor)
    if (bg && bg.a > 0.5 && luma(bg) > 0.78) {
      el.style.setProperty('background-color', 'transparent', 'important')
      // Many email tables also set bgcolor= or background= HTML attributes;
      // strip those so a re-layout (e.g. lazy-loaded image) can't reapply
      // the white surface from the attribute.
      if (el.hasAttribute('bgcolor')) el.removeAttribute('bgcolor')
    }
    const fg = parseRGB(cs.color)
    if (fg && fg.a > 0.5 && luma(fg) < 0.30) {
      el.style.setProperty('color', '#e6eaf2', 'important')
    }
  }
}

// originalCSS: white card, no filters. Email renders exactly as authored.
const originalCSS = `
  ${fitLayoutCSS}
  html{color-scheme:light;background:#ffffff}
  body{margin:0;padding:12px 16px;box-sizing:border-box;color-scheme:light;background:#ffffff;color:#1f2937;font-family:system-ui,-apple-system,Segoe UI,Roboto,sans-serif;font-size:13px;line-height:1.5;overflow-wrap:break-word}
  a{color:#1d4ed8}
  img{max-width:100%;height:auto}
  ${blockedImagesCSS}
`

// fitMessageDocument fits fixed-width HTML emails (such as 600-640px centered
// table notifications whose responsive <style> @media rules were stripped by
// sanitization) inside the iframe's current width without clipping or off-center
// drift. Emails that already fit stay completely unscaled (no transform, native
// subpixel font AA). When content overflows, the content box is widened to its
// natural width so centered tables align symmetrically inside it, then scaled
// to fit the stage width with the stage height clamped to the scaled height.
export function fitMessageDocument(doc: Document): { scale: number; height: number } {
  const body = doc.body
  if (!body) return { scale: 1, height: 0 }
  const firstChild = body.firstElementChild as HTMLElement | null
  const stage = firstChild?.getAttribute('data-spk-fit') === FIT_STAGE_ATTR ? firstChild : null
  const stageChild = stage?.firstElementChild as HTMLElement | null
  const content = stageChild?.getAttribute('data-spk-fit') === FIT_CONTENT_ATTR ? stageChild : null

  if (!stage || !content) {
    return { scale: 1, height: Math.ceil(body.scrollHeight) + 8 }
  }

  // Always reset prior fit styles first so wide -> narrow -> wide restores
  // full unscaled layout cleanly and probes true natural width.
  stage.style.height = ''
  stage.style.overflow = ''
  content.style.width = ''
  content.style.transform = ''
  content.style.transformOrigin = ''

  const availableWidth = stage.clientWidth
  let scale = 1

  if (availableWidth > 1) {
    let naturalWidth = content.scrollWidth
    const contentLeft = content.getBoundingClientRect().left
    // Also detect visible wrappers whose inline `overflow: hidden` clips an
    // even wider fixed-width table inside (skip <=2px hidden preheaders and
    // intentional scrollable `overflow: auto|scroll` blocks).
    for (const el of content.querySelectorAll<HTMLElement>('[style*="overflow" i]')) {
      if (el.clientWidth <= 2 || el.clientHeight <= 2) continue
      if (el.style.overflowX !== 'hidden' && el.style.overflow !== 'hidden') continue
      if (el.scrollWidth > el.clientWidth + 1) {
        const borderX = Math.max(0, el.offsetWidth - el.clientWidth)
        const needed = el.getBoundingClientRect().left - contentLeft + el.scrollWidth + borderX
        if (needed > naturalWidth) naturalWidth = needed
      }
    }

    if (naturalWidth > availableWidth + 1) {
      const targetWidth = Math.ceil(naturalWidth)
      content.style.width = `${targetWidth}px`

      // Re-check in case a content-box child (e.g. `width: 100%; padding: 20px`)
      // expanded past `targetWidth` when the content container widened.
      const effectiveWidth = Math.max(targetWidth, content.scrollWidth)
      scale = availableWidth / effectiveWidth

      content.style.transformOrigin = 'top left'
      content.style.transform = `scale(${scale})`

      const unscaledHeight = Math.max(content.scrollHeight, content.offsetHeight)
      stage.style.height = `${Math.ceil(unscaledHeight * scale)}px`
      stage.style.overflow = 'hidden'
    }
  }

  return { scale, height: Math.ceil(body.scrollHeight) + 8 }
}

export default function MessageBody({ msg }: { msg: MessageDTO }) {
  const ref = useRef<HTMLIFrameElement>(null)
  // Keep the card's space while a theme/remote-content reload is prepared.
  const height = useRef(0)
  const [html, setHtml] = useState(msg.body_html)
  const [hasBlocked, setHasBlocked] = useState(false)
  const [adapted, setAdapted] = useState(true)

  useEffect(() => {
    setHtml(msg.body_html)
    setHasBlocked(/data-spk-original-src/.test(msg.body_html))
  }, [msg.body_html])

  const css = adapted ? adaptedCSS : originalCSS
  const srcDoc = `<!doctype html><html><head><meta charset="utf-8"><style>${css}</style></head><body><div data-spk-fit="${FIT_STAGE_ATTR}"><div data-spk-fit="${FIT_CONTENT_ATTR}">${html}</div></div></body></html>`

  // On every iframe (re)load: resize to content height AND wire up a click
  // interceptor so <a> taps open in the system browser instead of trying to
  // navigate inside the sandboxed iframe (which silently does nothing).
  // We track the document and the click handler in a ref-like pair so the
  // cleanup can remove the listener — without that, srcDoc reloads (toggling
  // adapted/original, marking remote-content allowed) would accumulate
  // listeners on the same document object.
  useLayoutEffect(() => {
    const f = ref.current; if (!f) return
    let activeDoc: Document | null = null
    let activeWin: Window | null = null
    let activeClick: ((e: Event) => void) | null = null
    let activeWheel: ((e: WheelEvent) => void) | null = null
    let frame = 0
    let resizeFrame = 0
    let disposeSizing = () => {}
    const onLoad = () => {
      const doc = f.contentDocument
      // A new iframe starts with a complete about:blank document. It is not
      // the email: measuring it exposes a small strip of the next document
      // before its colors have been adapted. Wait only for srcdoc parsing,
      // not resource-dependent load (an allowed image can be arbitrarily slow).
      if (!doc || doc.URL !== 'about:srcdoc' || doc.readyState === 'loading' || !doc.body || doc === activeDoc) return
      disposeSizing()
      if (activeWheel) f.removeEventListener('wheel', activeWheel as EventListener, true)
      // Strip any handlers from a previous load before installing new ones.
      if (activeDoc) {
        if (activeClick) {
          activeDoc.removeEventListener('click', activeClick, true)
          activeDoc.removeEventListener('auxclick', activeClick, true)
        }
        if (activeWheel) activeDoc.removeEventListener('wheel', activeWheel, true)
      }
      if (activeWin && activeWheel) {
        activeWin.removeEventListener('wheel', activeWheel, true)
      }
      // Dark-theme adaptation runs BEFORE the height measurement, since
      // restyling can change body height (transparent backgrounds don't
      // reflow but a future change might).
      if (adapted) adaptDarkTheme(doc)
      // Disarm every external <a href> by moving the URL into a data attr
      // and removing the live href. Without this, even a capture-phase
      // click + preventDefault loses the race against engine activation
      // in some WebKitGTK builds: the iframe ends up navigating to the
      // link target (which then strips our adapter and renders the
      // remote page's white background, or a broken error page if the
      // server refuses framing).
      //
      // Without href, the default click action is nothing — our click
      // handler is then free to read data-spk-href and route through
      // openExternal. cid: and mailto: are passed through openExternal
      // as-is; #anchor jumps stay live (they'd just scroll the iframe).
      for (const a of doc.querySelectorAll<HTMLAnchorElement>('a[href]')) {
        const href = a.getAttribute('href') || ''
        if (!href || href.startsWith('#') || href.startsWith('cid:')) continue
        a.setAttribute('data-spk-href', href)
        a.removeAttribute('href')
        a.style.cursor = 'pointer'
      }
      let contentObserver: MutationObserver | null = null
      let lastWidth = f.clientWidth
      let prevWidth = lastWidth
      let lastResizeAt = 0
      let lastScale = 1
      let pendingKeepMinHeight = false
      const measure = (keepMinHeight = false) => {
        const fitted = fitMessageDocument(doc)
        lastScale = fitted.scale
        height.current = keepMinHeight ? Math.max(fitted.height, height.current) : fitted.height
        f.style.height = height.current + 'px'
        // Discard mutations caused by fitMessageDocument's own style writes so
        // the MutationObserver does not re-trigger another measurement pass.
        contentObserver?.takeRecords()
      }
      measure()
      // Observe causes of intrinsic size changes, not body height itself.
      // A body ResizeObserver feeds back through iframe viewport units (100vh
      // plus padding grows forever). Parent height writes cannot trigger these
      // content/resource observers; width changes still remeasure wrapped text
      // and refit fixed-width layouts.
      const scheduleMeasure = (keepMinHeight = false) => {
        if (keepMinHeight) pendingKeepMinHeight = true
        if (resizeFrame) return
        resizeFrame = requestAnimationFrame(() => {
          const keep = pendingKeepMinHeight
          pendingKeepMinHeight = false
          resizeFrame = 0
          measure(keep)
        })
      }
      const onResourceEvent = () => scheduleMeasure()
      contentObserver = new MutationObserver(() => scheduleMeasure())
      contentObserver.observe(doc.body, { subtree: true, childList: true, characterData: true, attributes: true })
      const resize = new ResizeObserver(() => {
        const nextWidth = f.clientWidth
        if (nextWidth === lastWidth) return
        const now = Date.now()
        // Prevent scrollbar-hysteresis oscillation on scaled emails: when a
        // vertical scrollbar appears (<=20px width drop), a scaled email gets
        // slightly shorter and can make the scrollbar disappear again. Keep the
        // taller height once on that narrow bounce so layout settles immediately.
        const scrollbarBounce =
          lastScale < 1 &&
          nextWidth === prevWidth &&
          nextWidth < lastWidth &&
          lastWidth - nextWidth <= 20 &&
          now - lastResizeAt < 250
        prevWidth = lastWidth
        lastWidth = nextWidth
        lastResizeAt = now
        scheduleMeasure(scrollbarBounce)
      })
      resize.observe(f)
      doc.addEventListener('load', onResourceEvent, true)
      doc.addEventListener('error', onResourceEvent, true)
      doc.fonts?.addEventListener('loadingdone', onResourceEvent)
      disposeSizing = () => {
        contentObserver?.disconnect()
        resize.disconnect()
        doc.removeEventListener('load', onResourceEvent, true)
        doc.removeEventListener('error', onResourceEvent, true)
        doc.fonts?.removeEventListener('loadingdone', onResourceEvent)
      }
      const onClick = (e: Event) => {
        const target = (e.target as Element | null)?.closest?.('a') as HTMLAnchorElement | null
        if (!target) return
        const href = target.getAttribute('data-spk-href') || target.getAttribute('href') || ''
        if (!href || href.startsWith('#')) return
        e.preventDefault()
        openExternal(href)
      }
      // Capture phase so we run BEFORE any default behavior the engine
      // might attach to the link's bubble-phase target.
      doc.addEventListener('click', onClick, true)
      doc.addEventListener('auxclick', onClick, true)
      // Wheel events do NOT bubble through iframe boundaries, so spinning
      // the mouse wheel inside the email body would otherwise dead-end at
      // the iframe's window (which itself has nothing to scroll because
      // iframe height === body.scrollHeight). Forward the deltas to the
      // nearest scrollable ancestor of the iframe — typically the <main>
      // panel that wraps ThreadView.
      //
      // deltaMode normalisation: WheelEvent.deltaY can arrive in pixels (0),
      // lines (1) or pages (2) depending on the input device + engine
      // (WebKitGTK and older Chromium often use lines, where deltaY is just
      // 1–5). Forwarding the raw value would scroll only a few pixels per
      // tick and look like the wheel does nothing. Convert to pixels so
      // line/page modes match what the native scroll path would do.
      const LINE_HEIGHT = 16
      const findScroller = (): HTMLElement | null => {
        // Walk the iframe's ancestor chain in the PARENT document, looking
        // for the closest ancestor whose computed overflow-y is auto/scroll
        // AND that actually has scrollable content. Tag-based selectors
        // (looking for <main>) were brittle: a future layout change that
        // wraps <main> in another scroll host would silently regress.
        const ownerWin = f.ownerDocument?.defaultView ?? window
        let el: HTMLElement | null = f.parentElement
        while (el) {
          const cs = ownerWin.getComputedStyle(el)
          if ((cs.overflowY === 'auto' || cs.overflowY === 'scroll') &&
              el.scrollHeight > el.clientHeight) {
            return el
          }
          el = el.parentElement
        }
        return (f.ownerDocument?.scrollingElement as HTMLElement | null) ?? null
      }
      // Cross-binding dedupe: we attach the SAME handler to three targets
      // (iframe element / iframe doc / iframe window) so at least one
      // dispatch path fires under any engine. Once a path delivers an
      // event, the others would deliver THE SAME event again — fold them
      // by remembering the last seen WheelEvent and skipping duplicates.
      // (WheelEvent identity is reliable here because each user-tick
      // produces one trusted event object that gets dispatched on each
      // target in sequence.)
      let lastWheel: WheelEvent | null = null
      const onWheel = (e: WheelEvent) => {
        if (e === lastWheel) return
        lastWheel = e
        const scroller = findScroller()
        if (!scroller) return
        let dx = e.deltaX, dy = e.deltaY
        if (e.deltaMode === 1) { dx *= LINE_HEIGHT; dy *= LINE_HEIGHT }
        else if (e.deltaMode === 2) {
          dx *= scroller.clientWidth
          dy *= scroller.clientHeight
        }
        // Direct scrollTop/Left assignment instead of scrollBy — WebKitGTK
        // quirk: scrollBy with behavior:'auto' occasionally no-ops on a
        // freshly-mounted iframe. Property assignment is the older API but
        // works uniformly across engines.
        scroller.scrollTop += dy
        scroller.scrollLeft += dx
        e.preventDefault()
      }
      // Bind wheel on THREE targets: (a) the iframe ELEMENT in the parent
      // document (capture phase — fires before the iframe consumes the
      // wheel internally on engines that route wheel through the parent
      // first); (b) the iframe document; (c) the iframe contentWindow.
      // Different engines route wheel to different targets and we cannot
      // tell at runtime which path the user's WebKitGTK build uses, so we
      // attach to all three. preventDefault on the first one to fire wins
      // — the others run too but their preventDefault is a no-op once the
      // event is already cancelled, so duplicate scroll deltas are not a
      // concern.
      f.addEventListener('wheel', onWheel as EventListener, { passive: false, capture: true })
      doc.addEventListener('wheel', onWheel, { passive: false, capture: true })
      const win = doc.defaultView
      if (win) {
        win.addEventListener('wheel', onWheel as EventListener, { passive: false, capture: true })
      }
      activeDoc = doc
      activeWin = win
      activeClick = onClick
      activeWheel = onWheel
      f.style.visibility = 'visible'
    }
    f.addEventListener('load', onLoad)
    // Poll across the initial document replacement. Preparing in the parent's
    // animation frame keeps adaptation, height and reveal in one paint. The
    // iframe stays mounted so parsing/images/layout can progress while hidden.
    const prepare = () => {
      onLoad()
      if (!activeDoc) frame = requestAnimationFrame(prepare)
    }
    prepare()
    return () => {
      cancelAnimationFrame(frame)
      cancelAnimationFrame(resizeFrame)
      disposeSizing()
      f.removeEventListener('load', onLoad)
      if (activeWheel) f.removeEventListener('wheel', activeWheel as EventListener, true)
      if (activeDoc) {
        if (activeClick) {
          activeDoc.removeEventListener('click', activeClick, true)
          activeDoc.removeEventListener('auxclick', activeClick, true)
        }
        if (activeWheel) activeDoc.removeEventListener('wheel', activeWheel, true)
      }
      if (activeWin && activeWheel) {
        activeWin.removeEventListener('wheel', activeWheel as EventListener, true)
      }
    }
  }, [srcDoc, adapted])

  if (!html) {
    return <pre className="max-w-[80ch] whitespace-pre-wrap px-5 py-4 font-mono text-[13px] leading-relaxed text-fg">{msg.body_text}</pre>
  }

  const wrapperBg = adapted ? 'bg-ink-950' : 'bg-white'

  return (
    <div className="px-5 py-3">
      <div className={`relative min-h-10 rounded-md overflow-hidden ${wrapperBg}`}>
        {/* Floating controls in the top-right corner of the body card —
            keeps the chrome out of the message header but right at hand
            for when the user wants to flip styling or unblock images.
            "Show remote content" (less common, more weighty action) sits
            on the left; the style toggle on the right. */}
        <div className="absolute top-2 right-2 z-10 flex gap-1.5">
          {hasBlocked && (
            <button
              onClick={async () => {
                const updated = await client.allowRemote(msg.id)
                setHtml(updated); setHasBlocked(false)
              }}
              className="text-[11px] rounded border border-edge-strong bg-ink-850/90 backdrop-blur px-2 py-0.5 text-fg-sub hover:text-fg hover:bg-ink-800">
              Show remote content
            </button>
          )}
          <button
            onClick={() => setAdapted(v => !v)}
            title={adapted ? 'Show as authored (light card)' : 'Adapt to dark theme'}
            className="text-[11px] rounded border border-edge-strong bg-ink-850/90 backdrop-blur px-2 py-0.5 text-fg-sub hover:text-fg hover:bg-ink-800">
            {adapted ? 'Original' : 'Dark adapt'}
          </button>
        </div>
        <iframe
          key={srcDoc}
          ref={ref}
          title="Message body"
          // allow-scripts is required for event dispatch INSIDE the iframe
          // to function on WebKitGTK: without it, the iframe's JS engine
          // is dormant and listeners attached from parent JS on
          // contentDocument/contentWindow are never invoked, so wheel
          // forwarding and link-click capture silently no-op. (Chromium
          // is more lenient and dispatches anyway, which is why
          // browser-mode worked.) Email-supplied JS cannot run because
          // bluemonday's UGC policy strips <script>, on*= handlers, and
          // javascript:/expression()/@import URL schemes BEFORE the body
          // is persisted — see internal/mime/sanitize.go. The only code
          // that runs in the iframe is the empty default; we still apply
          // dark theme + disarm anchors via parent contentDocument
          // mutation (which allow-same-origin permits).
          sandbox="allow-same-origin allow-scripts"
          // No <base target="_blank"> — without `allow-popups` in the
          // sandbox, target="_blank" navigation is silently blocked by the
          // engine before our capture-phase click handler can act on
          // it. Default target=_self is fine: the click handler runs first
          // (capture phase, preventDefault) and routes through
          // openExternal, so the iframe never attempts the navigation.
          srcDoc={srcDoc}
          className="w-full border-0"
          style={{ height: height.current, visibility: 'hidden', background: 'transparent' }}
        />
      </div>
    </div>
  )
}
