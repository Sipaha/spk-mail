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
  contentScrollWidth: number | ((widthStyle: string) => number)
  contentHeight: number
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

  const padY = opts.bodyPadY ?? 28
  let stageWidth = opts.stageClientWidth
  const getScrollWidth = () =>
    typeof opts.contentScrollWidth === 'function'
      ? opts.contentScrollWidth(content.style.width)
      : opts.contentScrollWidth

  Object.defineProperty(stage, 'clientWidth', { configurable: true, get: () => stageWidth })
  Object.defineProperty(content, 'scrollWidth', { configurable: true, get: getScrollWidth })
  Object.defineProperty(content, 'scrollHeight', { configurable: true, get: () => opts.contentHeight })
  Object.defineProperty(content, 'offsetHeight', { configurable: true, get: () => opts.contentHeight })
  Object.defineProperty(doc.body, 'scrollHeight', {
    configurable: true,
    get: () => {
      const clamped = stage.style.height ? parseFloat(stage.style.height) : opts.contentHeight
      return clamped + padY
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
  it('leaves fluid emails that already fit completely unscaled', () => {
    const { doc, stage, content } = makeFitDoc({
      stageClientWidth: 600,
      contentScrollWidth: 600,
      contentHeight: 320,
    })

    const res = fitMessageDocument(doc)
    expect(res.scale).toBe(1)
    expect(res.height).toBe(320 + 28 + 8)
    expect(content.style.width).toBe('')
    expect(content.style.transform).toBe('')
    expect(content.style.transformOrigin).toBe('')
    expect(stage.style.height).toBe('')
    expect(stage.style.overflow).toBe('')
  })

  it('scales overflowing fixed-width emails to fit and clamps stage height accurately', () => {
    const { doc, stage, content } = makeFitDoc({
      stageClientWidth: 360,
      contentScrollWidth: 640,
      contentHeight: 800,
    })

    const res = fitMessageDocument(doc)
    const expectedScale = 360 / 640
    expect(res.scale).toBeCloseTo(expectedScale, 6)
    expect(content.style.width).toBe('640px')
    expect(content.style.transformOrigin).toBe('top left')
    expect(content.style.transform).toBe(`scale(${expectedScale})`)
    expect(stage.style.height).toBe(`${Math.ceil(800 * expectedScale)}px`)
    expect(stage.style.overflow).toBe('hidden')
    expect(res.height).toBe(Math.ceil(800 * expectedScale) + 28 + 8)
  })

  it('restores unscaled layout cleanly across wide -> narrow -> wide resize round-trips', () => {
    const { doc, stage, content, setStageWidth } = makeFitDoc({
      stageClientWidth: 800,
      contentScrollWidth: () => 640,
      contentHeight: 600,
    })

    // Wide: unscaled
    expect(fitMessageDocument(doc).scale).toBe(1)
    expect(content.style.transform).toBe('')

    // Narrow: scaled to fit
    setStageWidth(400)
    const narrow = fitMessageDocument(doc)
    expect(narrow.scale).toBeCloseTo(400 / 640, 6)
    expect(content.style.width).toBe('640px')
    expect(content.style.transform).toContain('scale(')
    expect(stage.style.overflow).toBe('hidden')

    // Back to wide: transform, width, and stage height clamp are completely cleared
    setStageWidth(800)
    const restored = fitMessageDocument(doc)
    expect(restored.scale).toBe(1)
    expect(restored.height).toBe(600 + 28 + 8)
    expect(content.style.width).toBe('')
    expect(content.style.transform).toBe('')
    expect(content.style.transformOrigin).toBe('')
    expect(stage.style.height).toBe('')
    expect(stage.style.overflow).toBe('')
  })

  it('detects inner fixed-width tables clipped by a visible overflow:hidden wrapper and ignores hidden preheaders and scrollable blocks', () => {
    const { doc, content } = makeFitDoc({
      stageClientWidth: 360,
      contentScrollWidth: (w) => (w ? parseFloat(w) : 360),
      contentHeight: 500,
      innerHTML: `
        <div id="preheader" style="max-height: 0px; overflow: hidden;">Hidden preheader</div>
        <pre id="code" style="overflow: auto;">Very long scrollable log line</pre>
        <div id="card" style="max-width: 600px; overflow: hidden; margin: 0 auto;"><table><tr><td>Wide</td></tr></table></div>
      `,
    })

    const preheader = content.querySelector('#preheader') as HTMLElement
    Object.defineProperty(preheader, 'clientWidth', { value: 360 })
    Object.defineProperty(preheader, 'clientHeight', { value: 0 })
    Object.defineProperty(preheader, 'scrollWidth', { value: 1200 })

    const code = content.querySelector('#code') as HTMLElement
    Object.defineProperty(code, 'clientWidth', { value: 360 })
    Object.defineProperty(code, 'clientHeight', { value: 80 })
    Object.defineProperty(code, 'scrollWidth', { value: 1400 })

    const card = content.querySelector('#card') as HTMLElement
    Object.defineProperty(card, 'clientWidth', { value: 360 })
    Object.defineProperty(card, 'clientHeight', { value: 400 })
    Object.defineProperty(card, 'scrollWidth', { value: 600 })

    const res = fitMessageDocument(doc)
    // Must scale for the 600px visible overflow:hidden card, NOT the zero-height
    // preheader or the intentional overflow:auto code block.
    expect(res.scale).toBeCloseTo(360 / 600, 6)
    expect(content.style.width).toBe('600px')
  })

  it('accounts for content-box children that expand further when content width widens', () => {
    const { doc, content } = makeFitDoc({
      stageClientWidth: 360,
      // Simulates <div style="width:100%; padding:20px"> (content-box):
      // overflows by +40px both before and after widening.
      contentScrollWidth: (w) => (w ? parseFloat(w) + 40 : 400),
      contentHeight: 400,
    })

    const res = fitMessageDocument(doc)
    expect(content.style.width).toBe('400px')
    expect(res.scale).toBeCloseTo(360 / 440, 6)
  })
})

describe('MessageBody component', () => {
  it('wraps HTML emails in stage/content fit containers in both Dark adapted and Original modes', () => {
    const { container, getByRole } = render(
      <MessageBody msg={makeMsg({ body_html: '<table width="640"><tr><td>Mattermost</td></tr></table>' })} />,
    )
    const darkFrame = container.querySelector('iframe')!
    const darkDoc = darkFrame.getAttribute('srcdoc') || ''
    expect(darkDoc).toContain(':root{color-scheme:dark}')
    expect(darkDoc).toContain('data-spk-fit="stage"')
    expect(darkDoc).toContain('data-spk-fit="content"')
    expect(darkDoc).toContain('<table width="640">')

    fireEvent.click(getByRole('button', { name: 'Original' }))
    const origFrame = container.querySelector('iframe')!
    const origDoc = origFrame.getAttribute('srcdoc') || ''
    expect(origDoc).not.toContain(':root{color-scheme:dark}')
    expect(origDoc).toContain('data-spk-fit="stage"')
    expect(origDoc).toContain('data-spk-fit="content"')
    expect(origDoc).toContain('<table width="640">')
  })

  it('keeps plain-text emails in <pre> without rendering an iframe', () => {
    const { container } = render(
      <MessageBody msg={makeMsg({ body_html: '', body_text: 'Plain message body' })} />,
    )
    expect(container.querySelector('iframe')).toBeNull()
    expect(container.querySelector('pre')?.textContent).toBe('Plain message body')
  })
})
