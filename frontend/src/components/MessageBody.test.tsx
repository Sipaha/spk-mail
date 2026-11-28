import { describe, it, expect, vi, afterEach } from 'vitest'
import { render, fireEvent } from '@testing-library/react'
import MessageBody, { fitMessageDocument } from './MessageBody'
import type { MessageDTO } from '../api/types'

function makeMsg(overrides: Partial<MessageDTO> = {}): MessageDTO {
  return {
    id: 1,
    account_id: 1,
    folder_id: 1,
    subject: '[Mattermost] New Direct Message',
    from_addr: 'No-Reply Mattermost <mm@example.test>',
    to_addrs: ['alice@example.test'],
    date: 1700000000,
    flags: [],
    body_text: 'Plain fallback text',
    body_html: '<p>Hello</p>',
    attachments: [],
    ...overrides,
  }
}

function makeFitDoc(opts: {
  stageClientWidth: number
  contentScrollWidth: number
  contentHeight: number
  scrollbarHeight?: number
  bodyPadY?: number
  innerHTML?: string
}) {
  const doc = document.implementation.createHTMLDocument('email')
  const stage = doc.createElement('div')
  stage.setAttribute('data-spk-fit', 'stage')
  const content = doc.createElement('div')
  content.setAttribute('data-spk-fit', 'content')
  if (opts.innerHTML) content.innerHTML = opts.innerHTML
  stage.appendChild(content)
  doc.body.appendChild(stage)

  const padY = opts.bodyPadY ?? 24
  let stageWidth = opts.stageClientWidth
  const barH = opts.scrollbarHeight ?? 15

  Object.defineProperty(stage, 'clientWidth', { configurable: true, get: () => stageWidth })
  Object.defineProperty(stage, 'scrollWidth', {
    configurable: true,
    get: () => Math.max(stageWidth, opts.contentScrollWidth, content.style.width ? parseFloat(content.style.width) : 0),
  })
  Object.defineProperty(content, 'scrollWidth', { configurable: true, get: () => opts.contentScrollWidth })
  Object.defineProperty(doc.body, 'scrollHeight', {
    configurable: true,
    get: () => {
      const effectiveW = Math.max(opts.contentScrollWidth, content.style.width ? parseFloat(content.style.width) : 0)
      const hasHScroll = effectiveW > stageWidth
      return opts.contentHeight + (hasHScroll ? barH : 0) + padY
    },
  })

  return {
    doc,
    stage,
    content,
    setStageWidth: (w: number) => { stageWidth = w },
  }
}

afterEach(() => {
  vi.restoreAllMocks()
})

describe('fitMessageDocument', () => {
  it('measures fluid emails at 1:1 scale without writing transforms or inline sizes', () => {
    const { doc, stage, content } = makeFitDoc({
      stageClientWidth: 600,
      contentScrollWidth: 600,
      contentHeight: 320,
    })

    const res = fitMessageDocument(doc)
    expect(res.height).toBe(320 + 24 + 8)
    expect(content.style.width).toBe('')
    expect(content.style.transform).toBe('')
    expect(content.style.transformOrigin).toBe('')
    expect(stage.style.height).toBe('')
    expect(stage.style.overflow).toBe('')
  })

  it('never scales overflowing fixed-width emails and preserves horizontal scrollbar height', () => {
    const { doc, stage, content } = makeFitDoc({
      stageClientWidth: 360,
      contentScrollWidth: 640,
      contentHeight: 800,
      scrollbarHeight: 15,
    })

    const res = fitMessageDocument(doc)
    expect(res.height).toBe(800 + 15 + 24 + 8)
    expect(content.style.width).toBe('')
    expect(content.style.transform).toBe('')
    expect(content.style.transformOrigin).toBe('')
    expect(stage.style.height).toBe('')
    expect(stage.style.overflow).toBe('')
  })

  it('keeps unscaled layout and exact height across wide -> narrow -> wide round-trips', () => {
    const { doc, stage, content, setStageWidth } = makeFitDoc({
      stageClientWidth: 800,
      contentScrollWidth: 640,
      contentHeight: 600,
      scrollbarHeight: 15,
    })

    expect(fitMessageDocument(doc).height).toBe(600 + 24 + 8)
    expect(content.style.transform).toBe('')

    setStageWidth(460)
    expect(fitMessageDocument(doc).height).toBe(600 + 15 + 24 + 8)
    expect(content.style.transform).toBe('')
    expect(stage.style.overflow).toBe('')

    setStageWidth(800)
    expect(fitMessageDocument(doc).height).toBe(600 + 24 + 8)
    expect(content.style.transform).toBe('')
  })

  it('widens content at 1:1 scale for visible overflow:hidden clipped wrappers while ignoring preheaders and scrollable blocks', () => {
    const { doc, stage, content, setStageWidth } = makeFitDoc({
      stageClientWidth: 328,
      contentScrollWidth: 328,
      contentHeight: 500,
      scrollbarHeight: 15,
      innerHTML: `
        <div id="preheader" style="max-height: 0px; overflow: hidden;">Hidden preheader</div>
        <pre id="code" style="overflow: auto;">Very long scrollable log line</pre>
        <div id="card" style="max-width: 640px; overflow: hidden; margin: 0 auto;"><table width="640"><tr><td>Wide</td></tr></table></div>
      `,
    })

    const preheader = content.querySelector('#preheader') as HTMLElement
    Object.defineProperty(preheader, 'clientWidth', { configurable: true, get: () => 328 })
    Object.defineProperty(preheader, 'clientHeight', { configurable: true, get: () => 0 })
    Object.defineProperty(preheader, 'scrollWidth', { configurable: true, get: () => 1200 })

    const code = content.querySelector('#code') as HTMLElement
    Object.defineProperty(code, 'clientWidth', { configurable: true, get: () => 328 })
    Object.defineProperty(code, 'clientHeight', { configurable: true, get: () => 80 })
    Object.defineProperty(code, 'scrollWidth', { configurable: true, get: () => 1400 })

    const card = content.querySelector('#card') as HTMLElement
    Object.defineProperty(card, 'clientWidth', {
      configurable: true,
      get: () => {
        const w = content.style.width ? parseFloat(content.style.width) : stage.clientWidth
        return Math.min(640, w)
      },
    })
    Object.defineProperty(card, 'clientHeight', { configurable: true, get: () => 400 })
    Object.defineProperty(card, 'scrollWidth', { configurable: true, get: () => 640 })

    const narrow = fitMessageDocument(doc)
    // Must widen content to 640px for the visible overflow:hidden card (NOT the
    // zero-height preheader or overflow:auto code block), with ZERO transform!
    expect(content.style.width).toBe('640px')
    expect(content.style.transform).toBe('')
    expect(content.style.transformOrigin).toBe('')
    expect(stage.scrollWidth).toBe(640)
    expect(narrow.height).toBe(500 + 15 + 24 + 8)

    // Back to wide: content.style.width clears cleanly so no horizontal scroll remains.
    setStageWidth(800)
    const wide = fitMessageDocument(doc)
    expect(content.style.width).toBe('')
    expect(content.style.transform).toBe('')
    expect(wide.height).toBe(500 + 24 + 8)
  })
})

describe('MessageBody component', () => {
  it('uses horizontal scroll stage without double horizontal padding in Dark and Original modes', () => {
    const { container, getByRole } = render(
      <MessageBody msg={makeMsg({ body_html: '<table width="640"><tr><td>Mattermost</td></tr></table>' })} />,
    )
    const outerDark = container.firstElementChild as HTMLElement
    expect(outerDark.className).toBe('py-2')
    expect(outerDark.className).not.toContain('px-5')

    const darkFrame = container.querySelector('iframe')!
    const darkDoc = darkFrame.getAttribute('srcdoc') || ''
    expect(darkDoc).toContain(':root{color-scheme:dark}')
    expect(darkDoc).toContain('[data-spk-fit="stage"]{width:100%;overflow-x:auto;overflow-y:hidden}')
    expect(darkDoc).toContain('[data-spk-fit="content"]{display:flow-root;width:100%}')
    expect(darkDoc).toContain('data-spk-fit="stage"')
    expect(darkDoc).toContain('data-spk-fit="content"')
    expect(darkDoc).toContain('<table width="640">')

    fireEvent.click(getByRole('button', { name: 'Original' }))
    const outerOrig = container.firstElementChild as HTMLElement
    expect(outerOrig.className).toBe('px-2 py-2')

    const origFrame = container.querySelector('iframe')!
    const origDoc = origFrame.getAttribute('srcdoc') || ''
    expect(origDoc).not.toContain(':root{color-scheme:dark}')
    expect(origDoc).toContain('[data-spk-fit="stage"]{width:100%;overflow-x:auto;overflow-y:hidden}')
    expect(origDoc).toContain('data-spk-fit="stage"')
    expect(origDoc).toContain('data-spk-fit="content"')
    expect(origDoc).toContain('<table width="640">')
  })

  it('renders plain-text emails in full-width <pre> without max-w-[80ch] or an iframe', () => {
    const { container } = render(
      <MessageBody msg={makeMsg({ body_html: '', body_text: 'Plain message body' })} />,
    )
    expect(container.querySelector('iframe')).toBeNull()
    const pre = container.querySelector('pre')!
    expect(pre.textContent).toBe('Plain message body')
    expect(pre.className).toContain('w-full')
    expect(pre.className).not.toContain('max-w-[80ch]')
  })
})
