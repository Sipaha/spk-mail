const nextFrame = () => new Promise<void>(resolve => requestAnimationFrame(() => resolve()))
const frames = () => Array.from(document.querySelectorAll('iframe'))
const check = (value: unknown, message: string) => { if (!value) throw new Error(message) }

function sample() {
  return frames().map(f => {
    const doc = f.contentDocument
    const table = doc?.querySelector('table')
    return {
      height: f.clientHeight, url: doc?.URL, state: doc?.readyState,
      visible: getComputedStyle(f).visibility === 'visible',
      adapted: f.srcdoc.includes(':root{color-scheme:dark}'),
      background: table && f.contentWindow!.getComputedStyle(table).backgroundColor,
      text: doc?.body?.textContent,
    }
  })
}

/** Observe every animation frame, including the initial about:blank document. */
async function observe(count: number, dark = true) {
  const trace = []
  for (let i = 0; i < count; i++) {
    const state = sample()
    trace.push(state)
    for (const f of state) {
      if (!f.visible || !f.height) continue
      check(f.url === 'about:srcdoc', 'Initial about:blank was exposed')
      if (dark && f.adapted) check(f.background !== 'rgb(255, 255, 255)', 'White email background exposed before dark adaptation')
    }
    await nextFrame()
  }
  return trace
}

async function ready(dark = true) {
  const trace = await observe(12, dark)
  const state = sample()
  check(state.length === 7 && state.every(f => f.visible && f.height > 50), 'All seven messages must become readable before image load')
  if (dark) check(state.every(f => f.adapted && f.background !== 'rgb(255, 255, 255)'), 'Final adapted state must be dark')
  return trace
}

export async function runTransitionChecks(checkpoint: (stage: string, evidence: unknown) => Promise<void>) {
  while (!document.getElementById('open')) await nextFrame()
  const evidence: Record<string, unknown> = { agent: navigator.userAgent }
  document.getElementById('open')!.click()
  evidence.firstOpen = await ready()
  check(frames()[0].clientWidth > 700, 'Fixture must include production width utilities')
  check(frames().every(f => f.contentDocument!.readyState !== 'complete'), 'Resource delay must actually hold iframe load')
  await checkpoint('before-load', evidence)

  for (let i = 0; i < 3; i++) {
    document.getElementById('switch')!.click()
    await nextFrame()
  }
  evidence.rapidSwitch = await ready()
  check(frames().every(f => f.contentDocument!.body.textContent!.includes('Message 3-')), 'Only latest thread may be shown')
  document.getElementById('open')!.click()
  await nextFrame()
  check(frames().length === 0, 'Closing must unmount messages')
  document.getElementById('open')!.click()
  evidence.reopen = await ready()

  const first = () => frames()[0]
  const toggle = () => document.querySelector('section button')!.dispatchEvent(new MouseEvent('click', { bubbles: true }))
  const reservedHeight = first().clientHeight
  toggle()
  await nextFrame()
  if (getComputedStyle(first()).visibility === 'hidden') {
    check(first().clientHeight === reservedHeight, 'Mode reload must reserve the previous height')
  }
  evidence.original = await ready(false)
  check(first().contentWindow!.getComputedStyle(first().contentDocument!.querySelector('table')!).backgroundColor === 'rgb(255, 255, 255)', 'Original must preserve authored white background')
  await checkpoint('original', sample())
  toggle()
  evidence.backToDark = await ready()

  // Preserve routing, selection, quotes and wheel forwarding after repeated loads.
  const opened: string[] = []
  const originalOpen = window.open
  window.open = ((url: string) => { opened.push(url); return null }) as typeof window.open
  try {
    const a = first().contentDocument!.querySelector('a')!
    check(!a.hasAttribute('href'), 'External anchors must be disarmed before reveal')
    if (location.protocol === 'wails:') {
      const frameRect = first().getBoundingClientRect()
      const anchorRect = a.getBoundingClientRect()
      await checkpoint('native-link', { href: a.getAttribute('data-spk-href'), x: frameRect.x + anchorRect.x + anchorRect.width / 2, y: frameRect.y + anchorRect.y + anchorRect.height / 2 })
      check(opened.length === 0, 'Native routing should use Browser.OpenURL')
    } else {
      a.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }))
      check(opened.length === 1 && opened[0] === 'https://example.test/link', 'Link must route once through openExternal')
    }
  } finally { window.open = originalOpen }
  const doc = first().contentDocument!
  const range = doc.createRange()
  range.selectNodeContents(doc.querySelector('blockquote')!)
  const selection = first().contentWindow!.getSelection()!
  selection.removeAllRanges(); selection.addRange(range)
  check(selection.toString() === 'Quoted text', 'Email text must remain selectable')
  const main = document.querySelector('main')!
  main.scrollTop = 0
  doc.dispatchEvent(new WheelEvent('wheel', { deltaY: 3, deltaMode: 1, bubbles: true, cancelable: true }))
  check(main.scrollTop === 48, 'Wheel line deltas must forward exactly once')
  main.scrollTop = 0
  if (location.protocol === 'wails:') {
    const rect = first().getBoundingClientRect()
    await checkpoint('native-wheel', { x: rect.x + 50, y: rect.y + 50 })
    check(main.scrollTop > 0, 'Trusted native wheel must scroll the parent')
    main.scrollTop = 0
  }

  // The initial load must not be the only opportunity to size the document.
  const before = first().clientHeight
  // Separate pool: all normal-origin connections may be occupied by images.
  await fetch('http://localhost:5186/release')
  await observe(12)
  check(first().contentDocument!.readyState === 'complete', 'Delayed image must finish loading')
  check(first().clientHeight > before + 100, 'Iframe must grow after delayed image load')
  const img = first().contentDocument!.querySelector('img')!
  img.style.height = '300px'
  await observe(6)
  check(first().clientHeight >= before + 250, 'Sizing must follow later content changes')
  img.style.height = '20px'
  await observe(6)
  check(first().clientHeight < before + 50, 'Iframe must also shrink after content changes')
  evidence.afterResources = sample()
  await checkpoint('after-resources', evidence.afterResources)
  const paragraph = first().contentDocument!.createElement('p')
  paragraph.textContent = 'Wrapped long email text '.repeat(40)
  first().contentDocument!.body.append(paragraph)
  await observe(6)
  const wide = first().clientHeight
  main.style.width = '350px'
  await observe(6)
  check(first().clientHeight > wide, 'Width changes must remeasure wrapped email text')
  const fluidContent = first().contentDocument!.querySelector<HTMLElement>('[data-spk-fit="content"]')!
  check(first().contentWindow!.getComputedStyle(fluidContent).transform === 'none', 'Fluid email must stay unscaled at narrow widths')
  main.style.width = ''
  paragraph.remove()
  await observe(6)
  document.getElementById('viewport')!.click()
  await observe(12)
  const viewportStart = first().clientHeight
  await observe(20)
  check(first().clientHeight === viewportStart, 'Viewport-relative mail must not cause an iframe resize feedback loop')
  evidence.viewportHeight = sample()
  await checkpoint('viewport-height', evidence.viewportHeight)

  // Fixed-width centered table email (Mattermost 640px notification without
  // <style> @media rules): must stay centered and unclipped across narrow/wide
  // resizes in both Dark adapted and Original modes with accurate height.
  const measureFixedLayout = () => {
    const f = first()
    const d = f.contentDocument!
    const win = f.contentWindow!
    const content = d.querySelector<HTMLElement>('[data-spk-fit="content"]')!
    const card = d.getElementById('mm-card')!
    const heading = d.getElementById('mm-heading')!
    const cta = d.getElementById('mm-cta')!
    const cardRect = card.getBoundingClientRect()
    const headingRect = heading.getBoundingClientRect()
    const ctaRect = cta.getBoundingClientRect()
    const frameWidth = f.clientWidth
    const frameHeight = f.clientHeight
    const frameCenter = frameWidth / 2
    return {
      frameWidth,
      frameHeight,
      transform: win.getComputedStyle(content).transform,
      cardLeft: cardRect.left,
      cardRight: cardRect.right,
      cardBottom: cardRect.bottom,
      cardCenterOffset: Math.abs((cardRect.left + cardRect.right) / 2 - frameCenter),
      headingRight: headingRect.right,
      ctaCenterOffset: Math.abs((ctaRect.left + ctaRect.right) / 2 - frameCenter),
      ctaRight: ctaRect.right,
      cardBg: win.getComputedStyle(card).backgroundColor,
    }
  }
  const assertFixedFitsAndCenters = (label: string, expectScaled: boolean, expectDark: boolean) => {
    const m = measureFixedLayout()
    check(m.cardLeft >= 0, `${label}: card left edge clipped (${m.cardLeft})`)
    check(m.cardRight <= m.frameWidth + 1.5, `${label}: card right edge clipped (${m.cardRight} > ${m.frameWidth})`)
    check(m.headingRight <= m.frameWidth + 1.5, `${label}: heading right edge clipped (${m.headingRight} > ${m.frameWidth})`)
    check(m.ctaRight <= m.frameWidth + 1.5, `${label}: CTA right edge clipped (${m.ctaRight} > ${m.frameWidth})`)
    check(m.cardCenterOffset <= 2.5, `${label}: card center drifted from pane center by ${m.cardCenterOffset}px`)
    check(m.ctaCenterOffset <= 2.5, `${label}: CTA center drifted from pane center by ${m.ctaCenterOffset}px`)
    check(m.cardBottom <= m.frameHeight + 1, `${label}: iframe height truncated card (${m.cardBottom} > ${m.frameHeight})`)
    check(m.frameHeight - m.cardBottom < 90, `${label}: excess blank space below email (${m.frameHeight - m.cardBottom}px)`)
    if (expectScaled) {
      check(m.transform !== 'none', `${label}: expected scale transform when narrower than 640px`)
    } else {
      check(m.transform === 'none', `${label}: expected unscaled layout when wide enough (${m.transform})`)
    }
    if (expectDark) {
      check(m.cardBg !== 'rgb(255, 255, 255)', `${label}: expected dark adapted surface`)
    } else {
      check(m.cardBg === 'rgb(255, 255, 255)', `${label}: expected authored white surface in Original mode`)
    }
    return m
  }

  document.getElementById('fixed-email')!.click()
  await observe(12)
  check(frames().length === 1 && first().clientHeight > 100, 'Fixed-width fixture must render')
  const fixedWideDark = assertFixedFitsAndCenters('fixed-wide-dark', false, true)

  // Resize narrower to 460px, then 360px (matches narrow reading pane).
  main.style.width = '460px'
  await observe(8)
  const fixedMidDark = assertFixedFitsAndCenters('fixed-460-dark', true, true)
  check(fixedMidDark.frameHeight < fixedWideDark.frameHeight, 'Scaled narrow email must shrink iframe height proportionally')

  main.style.width = '360px'
  await observe(8)
  const fixedNarrowDark = assertFixedFitsAndCenters('fixed-360-dark', true, true)
  check(fixedNarrowDark.frameHeight < fixedMidDark.frameHeight, 'Narrower scale must reduce iframe height further')
  await checkpoint('fixed-narrow-dark', fixedNarrowDark)

  // Confirm links, text selection, and wheel forwarding still work while scaled.
  const scaledOpened: string[] = []
  const origWinOpen = window.open
  window.open = ((url: string) => { scaledOpened.push(url); return null }) as typeof window.open
  try {
    const cta = first().contentDocument!.getElementById('mm-cta')!
    check(!cta.hasAttribute('href') && cta.getAttribute('data-spk-href') === 'https://mm.example.test/dm/42', 'Scaled email link must stay disarmed')
    if (location.protocol !== 'wails:') {
      cta.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }))
      check(scaledOpened.length === 1 && scaledOpened[0] === 'https://mm.example.test/dm/42', 'Scaled email link must route once')
    }
  } finally { window.open = origWinOpen }
  const scaledDoc = first().contentDocument!
  const scaledRange = scaledDoc.createRange()
  scaledRange.selectNodeContents(scaledDoc.querySelector('blockquote')!)
  const scaledSel = first().contentWindow!.getSelection()!
  scaledSel.removeAllRanges(); scaledSel.addRange(scaledRange)
  check(scaledSel.toString().includes('narrow pane centering fix'), 'Scaled email text must remain selectable')
  const prevMainHeight = main.style.height
  main.style.height = '180px'
  main.scrollTop = 0
  scaledDoc.dispatchEvent(new WheelEvent('wheel', { deltaY: 3, deltaMode: 1, bubbles: true, cancelable: true }))
  check(main.scrollTop === 48, 'Wheel forwarding must still work once on scaled email')
  main.scrollTop = 0
  main.style.height = prevMainHeight

  // Toggle Original mode while narrow (360px) and verify centering/fitting.
  toggle()
  await observe(12, false)
  const fixedNarrowOriginal = assertFixedFitsAndCenters('fixed-360-original', true, false)
  await checkpoint('fixed-narrow-original', fixedNarrowOriginal)

  // Resize back to wide while in Original mode, then toggle back to Dark.
  main.style.width = ''
  await observe(8, false)
  const fixedWideOriginal = assertFixedFitsAndCenters('fixed-wide-original', false, false)
  toggle()
  await observe(12, true)
  const fixedWideRestored = assertFixedFitsAndCenters('fixed-wide-restored', false, true)
  check(Math.abs(fixedWideRestored.frameHeight - fixedWideDark.frameHeight) <= 2, 'Wide -> narrow -> wide round-trip must restore exact unscaled height')

  // Stability check after repeated resizes: no ResizeObserver/MutationObserver loop.
  for (const w of ['480px', '350px', '520px', '390px', '']) {
    main.style.width = w
    await nextFrame()
  }
  await observe(10)
  const settledHeight = first().clientHeight
  await observe(12)
  check(first().clientHeight === settledHeight, 'Repeated resizes must settle with no observer feedback loop')
  evidence.fixedLayout = {
    fixedWideDark,
    fixedMidDark,
    fixedNarrowDark,
    fixedNarrowOriginal,
    fixedWideOriginal,
    fixedWideRestored,
  }
  await checkpoint('fixed-wide-restored', evidence.fixedLayout)
  return evidence
}
