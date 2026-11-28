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
  const fluidStage = first().contentDocument!.querySelector<HTMLElement>('[data-spk-fit="stage"]')!
  const fluidContent = first().contentDocument!.querySelector<HTMLElement>('[data-spk-fit="content"]')!
  check(first().contentWindow!.getComputedStyle(fluidContent).transform === 'none', 'Fluid email must stay unscaled at narrow widths')
  check(fluidStage.scrollWidth <= fluidStage.clientWidth + 1, `Fluid email must not horizontally overflow at narrow widths (${fluidStage.scrollWidth} > ${fluidStage.clientWidth})`)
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
  // <style> @media rules): must render at 1:1 native scale (transform === 'none')
  // at every width in both Dark adapted and Original modes, use available width
  // cleanly when wide, and scroll horizontally (stage.scrollWidth > clientWidth)
  // when narrower than 640px instead of zooming or clipping.
  const measureFixedLayout = () => {
    const f = first()
    const d = f.contentDocument!
    const win = f.contentWindow!
    const stage = d.querySelector<HTMLElement>('[data-spk-fit="stage"]')!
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
      stageClientWidth: stage.clientWidth,
      stageScrollWidth: stage.scrollWidth,
      stageScrollLeft: stage.scrollLeft,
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
  const assertFixedLayout = (label: string, expectOverflow: boolean, expectDark: boolean) => {
    const m = measureFixedLayout()
    check(m.transform === 'none', `${label}: expected unscaled 1:1 layout (got ${m.transform})`)
    check(m.cardLeft >= 0, `${label}: card left edge clipped (${m.cardLeft})`)
    check(m.cardBottom <= m.frameHeight + 1, `${label}: iframe height truncated card (${m.cardBottom} > ${m.frameHeight})`)
    check(m.frameHeight - m.cardBottom < 90, `${label}: excess blank space below email (${m.frameHeight - m.cardBottom}px)`)
    if (expectOverflow) {
      check(m.stageScrollWidth > m.stageClientWidth, `${label}: expected horizontal scroll overflow (${m.stageScrollWidth} <= ${m.stageClientWidth})`)
    } else {
      check(m.stageScrollWidth <= m.stageClientWidth + 1, `${label}: unexpected horizontal scroll when wide enough (${m.stageScrollWidth} > ${m.stageClientWidth})`)
      check(m.cardRight <= m.frameWidth + 1.5, `${label}: card right edge clipped (${m.cardRight} > ${m.frameWidth})`)
      check(m.headingRight <= m.frameWidth + 1.5, `${label}: heading right edge clipped (${m.headingRight} > ${m.frameWidth})`)
      check(m.ctaRight <= m.frameWidth + 1.5, `${label}: CTA right edge clipped (${m.ctaRight} > ${m.frameWidth})`)
      check(m.cardCenterOffset <= 2.5, `${label}: card center drifted from pane center by ${m.cardCenterOffset}px`)
      check(m.ctaCenterOffset <= 2.5, `${label}: CTA center drifted from pane center by ${m.ctaCenterOffset}px`)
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
  const fixedWideDark = assertFixedLayout('fixed-wide-dark', false, true)

  // Resize narrower to 460px, then 360px: must stay 1:1 unscaled with horizontal scroll.
  main.style.width = '460px'
  await observe(8)
  const fixedMidDark = assertFixedLayout('fixed-460-dark', true, true)

  main.style.width = '360px'
  await observe(8)
  const fixedNarrowDark = assertFixedLayout('fixed-360-dark', true, true)
  await checkpoint('fixed-narrow-dark', fixedNarrowDark)

  // Confirm horizontal scrolling works both via stage.scrollLeft and wheel
  // (deltaX and Shift+deltaY), without breaking vertical wheel forwarding.
  const narrowDoc = first().contentDocument!
  const narrowStage = narrowDoc.querySelector<HTMLElement>('[data-spk-fit="stage"]')!
  const beforeScrollRight = narrowDoc.getElementById('mm-card')!.getBoundingClientRect().right
  narrowStage.scrollLeft = 120
  check(narrowStage.scrollLeft >= 100, `stage.scrollLeft must advance when overflowing (got ${narrowStage.scrollLeft})`)
  const afterScrollRight = narrowDoc.getElementById('mm-card')!.getBoundingClientRect().right
  check(afterScrollRight < beforeScrollRight - 80, 'Scrolling stage.scrollLeft must reveal right side of overflowing card')
  narrowStage.scrollLeft = 0

  const prevMainHeight = main.style.height
  main.style.height = '180px'
  main.scrollTop = 0
  narrowDoc.dispatchEvent(new WheelEvent('wheel', { deltaX: 60, deltaY: 0, deltaMode: 0, bubbles: true, cancelable: true }))
  check(narrowStage.scrollLeft === 60, `Horizontal deltaX wheel must scroll stage.scrollLeft once (got ${narrowStage.scrollLeft})`)
  check(main.scrollTop === 0, 'Horizontal wheel must not scroll parent vertically')

  narrowDoc.dispatchEvent(new WheelEvent('wheel', { deltaX: 0, deltaY: 3, deltaMode: 1, shiftKey: true, bubbles: true, cancelable: true }))
  check(narrowStage.scrollLeft === 108, `Shift+wheel must scroll stage.scrollLeft once (got ${narrowStage.scrollLeft})`)
  check(main.scrollTop === 0, 'Shift+wheel must not scroll parent vertically')

  narrowDoc.dispatchEvent(new WheelEvent('wheel', { deltaY: 3, deltaMode: 1, bubbles: true, cancelable: true }))
  check(main.scrollTop === 48, 'Vertical wheel forwarding must still work once on overflowing email')
  check(narrowStage.scrollLeft === 108, 'Vertical wheel must not change stage.scrollLeft')
  narrowStage.scrollLeft = 0
  main.scrollTop = 0
  main.style.height = prevMainHeight

  // Confirm links and text selection still work on overflowing unscaled email.
  const narrowOpened: string[] = []
  const origWinOpen = window.open
  window.open = ((url: string) => { narrowOpened.push(url); return null }) as typeof window.open
  try {
    const cta = narrowDoc.getElementById('mm-cta')!
    check(!cta.hasAttribute('href') && cta.getAttribute('data-spk-href') === 'https://mm.example.test/dm/42', 'Overflowing email link must stay disarmed')
    if (location.protocol !== 'wails:') {
      cta.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }))
      check(narrowOpened.length === 1 && narrowOpened[0] === 'https://mm.example.test/dm/42', 'Overflowing email link must route once')
    }
  } finally { window.open = origWinOpen }
  const narrowRange = narrowDoc.createRange()
  narrowRange.selectNodeContents(narrowDoc.querySelector('blockquote')!)
  const narrowSel = first().contentWindow!.getSelection()!
  narrowSel.removeAllRanges(); narrowSel.addRange(narrowRange)
  check(narrowSel.toString().includes('narrow pane centering fix'), 'Overflowing email text must remain selectable')

  // Toggle Original mode while narrow (360px) and verify 1:1 unscaled horizontal scroll.
  toggle()
  await observe(12, false)
  const fixedNarrowOriginal = assertFixedLayout('fixed-360-original', true, false)
  await checkpoint('fixed-narrow-original', fixedNarrowOriginal)

  // Resize back to wide while in Original mode, then toggle back to Dark.
  main.style.width = ''
  await observe(8, false)
  const fixedWideOriginal = assertFixedLayout('fixed-wide-original', false, false)
  toggle()
  await observe(12, true)
  const fixedWideRestored = assertFixedLayout('fixed-wide-restored', false, true)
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

  // Clipped overflow:hidden wrapper around a 640px table (plus hidden preheader
  // and intentional overflow:auto code block): must widen content at 1:1 scale
  // so stage scrolls horizontally to reveal the right edge in Dark & Original,
  // without expanding for the preheader or scrollable code block.
  const assertClippedWrapper = (label: string, expectOverflow: boolean, expectDark: boolean) => {
    const f = first()
    const d = f.contentDocument!
    const win = f.contentWindow!
    const stage = d.querySelector<HTMLElement>('[data-spk-fit="stage"]')!
    const content = d.querySelector<HTMLElement>('[data-spk-fit="content"]')!
    const wrap = d.getElementById('clip-wrap')!
    const rightLink = d.getElementById('clip-right-link')!
    const code = d.getElementById('clip-code')!
    const transform = win.getComputedStyle(content).transform
    check(transform === 'none', `${label}: expected unscaled 1:1 transform (got ${transform})`)
    check(code.scrollWidth > code.clientWidth, `${label}: intentional overflow:auto code block must keep its own scroll`)
    const wrapBg = win.getComputedStyle(wrap).backgroundColor
    if (expectDark) {
      check(wrapBg !== 'rgb(255, 255, 255)', `${label}: expected dark adapted clipped wrapper`)
    } else {
      check(wrapBg === 'rgb(255, 255, 255)', `${label}: expected authored white clipped wrapper in Original mode`)
    }
    if (expectOverflow) {
      check(stage.scrollWidth >= 640 && stage.scrollWidth > stage.clientWidth, `${label}: clipped 640px wrapper must produce stage horizontal scroll (${stage.scrollWidth} vs ${stage.clientWidth})`)
      check(stage.scrollWidth < 800, `${label}: hidden preheader/code block must not inflate stage width (${stage.scrollWidth})`)
      check(wrap.scrollWidth <= wrap.clientWidth + 1, `${label}: wrapper must no longer clip its inner 640px table (${wrap.scrollWidth} > ${wrap.clientWidth})`)
      stage.scrollLeft = stage.scrollWidth - stage.clientWidth
      check(stage.scrollLeft > 0, `${label}: stage.scrollLeft must advance to reveal right edge`)
      const stageRect = stage.getBoundingClientRect()
      const rightRect = rightLink.getBoundingClientRect()
      check(rightRect.right <= stageRect.right + 1.5 && rightRect.left >= stageRect.left - 1, `${label}: right-edge CTA must be reachable inside scrolled stage (${rightRect.left}..${rightRect.right} vs ${stageRect.left}..${stageRect.right})`)
      stage.scrollLeft = 0
    } else {
      check(stage.scrollWidth <= stage.clientWidth + 1, `${label}: wide clipped-wrapper email must not horizontally scroll (${stage.scrollWidth} > ${stage.clientWidth})`)
      const stageRect = stage.getBoundingClientRect()
      const rightRect = rightLink.getBoundingClientRect()
      check(rightRect.right <= stageRect.right + 1.5, `${label}: right-edge CTA clipped at wide width`)
    }
    const wrapRect = wrap.getBoundingClientRect()
    check(wrapRect.bottom <= f.clientHeight + 1, `${label}: iframe height truncated clipped wrapper (${wrapRect.bottom} > ${f.clientHeight})`)
    return {
      frameWidth: f.clientWidth,
      frameHeight: f.clientHeight,
      stageClientWidth: stage.clientWidth,
      stageScrollWidth: stage.scrollWidth,
      transform,
    }
  }

  document.getElementById('clipped-email')!.click()
  await observe(12)
  const clippedWideDark = assertClippedWrapper('clipped-wide-dark', false, true)
  main.style.width = '360px'
  await observe(8)
  const clippedNarrowDark = assertClippedWrapper('clipped-360-dark', true, true)
  toggle()
  await observe(12, false)
  const clippedNarrowOriginal = assertClippedWrapper('clipped-360-original', true, false)
  main.style.width = ''
  await observe(8, false)
  const clippedWideOriginal = assertClippedWrapper('clipped-wide-original', false, false)
  toggle()
  await observe(12, true)
  evidence.clippedLayout = {
    clippedWideDark,
    clippedNarrowDark,
    clippedNarrowOriginal,
    clippedWideOriginal,
  }
  await checkpoint('clipped-wrapper-verified', evidence.clippedLayout)
  return evidence
}
