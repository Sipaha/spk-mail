import { useState } from 'react'
import { createRoot } from 'react-dom/client'
import MessageBody from '../../frontend/src/components/MessageBody'
import '../../frontend/src/styles/tailwind.css'
import type { MessageDTO } from '../../frontend/src/api/types'
import { runTransitionChecks } from './transition-checks'

// Realistic Mattermost-style fixed-width centered table notification after
// internal/mime/sanitize.go strips <style> @media rules while keeping safe
// inline width/min-width/padding/margin styles.
const MATTERMOST_FIXED_HTML = `<table align="center" border="0" cellpadding="0" cellspacing="0" width="100%" bgcolor="#f3f3f3" style="background-color:#f3f3f3;width:100%;"><tbody><tr><td align="center" style="padding:20px 0;"><table id="mm-card" align="center" border="0" cellpadding="0" cellspacing="0" width="640" bgcolor="#ffffff" style="width:640px;min-width:600px;margin:0 auto;background-color:#ffffff;border:1px solid #e5e7eb;border-radius:8px;"><tbody><tr><td style="padding:36px 56px;text-align:center;"><h2 id="mm-heading" style="margin:0 0 12px;font-size:24px;line-height:1.3;color:#111827;">@pavel.marchuk sent you a message</h2><p id="mm-subtext" style="margin:0 0 24px;font-size:15px;line-height:1.5;color:#374151;">While you were away, @pavel.marchuk sent you a Direct Message.</p><a id="mm-cta" href="https://mm.example.test/dm/42" style="display:inline-block;padding:12px 24px;background-color:#166de0;color:#ffffff;border-radius:4px;font-size:15px;font-weight:600;text-decoration:none;">Reply in Mattermost</a><table width="100%" border="0" cellpadding="0" cellspacing="0" style="margin-top:28px;border:1px solid #d1d5db;border-radius:6px;text-align:left;"><tbody><tr><td style="padding:18px 20px;"><div style="font-size:14px;font-weight:600;color:#111827;">@pavel.marchuk <span style="font-weight:400;color:#6b7280;">17:38 +07</span></div><blockquote style="margin:10px 0 0;color:#1f2937;">Can we check the narrow pane centering fix?</blockquote></td></tr></tbody></table></td></tr></tbody></table></td></tr></tbody></table>`

// Realistic fixed-width email wrapped inside a visible `overflow: hidden` box
// (plus a hidden preheader and an intentional `overflow: auto` code block).
const CLIPPED_WRAPPER_HTML = `<div id="clip-preheader" style="max-height:0px;overflow:hidden;opacity:0;">${'Hidden preheader summary text '.repeat(40)}</div><pre id="clip-code" style="overflow:auto;white-space:pre;margin:0 0 12px;padding:8px;border:1px solid #d1d5db;">${'scrollable_log_segment_'.repeat(35)}</pre><div id="clip-wrap" style="max-width:640px;overflow:hidden;margin:0 auto;background-color:#ffffff;border:1px solid #e5e7eb;border-radius:8px;"><table id="clip-card" width="640" border="0" cellpadding="0" cellspacing="0" style="width:640px;border-collapse:collapse;"><tbody><tr><td style="padding:20px;color:#111827;">Left column content</td><td id="clip-right-cell" style="padding:20px;text-align:right;white-space:nowrap;color:#111827;"><a id="clip-right-link" href="https://example.test/right-edge" style="display:inline-block;padding:8px 14px;background-color:#166de0;color:#ffffff;border-radius:4px;text-decoration:none;">Right Edge CTA</a></td></tr></tbody></table></div>`

function App() {
  const [generation, setGeneration] = useState(0)
  const [open, setOpen] = useState(false)
  const [viewport, setViewport] = useState(false)
  const [mode, setMode] = useState<'list' | 'fixed' | 'clipped'>('list')
  return <>
    <nav className="flex gap-5 p-3">
      <button id="open" onClick={() => { setMode('list'); setOpen(v => !v) }}>Open / close</button>
      <button id="switch" onClick={() => { setMode('list'); setGeneration(v => v + 1); setOpen(true) }}>Switch thread</button>
      <button id="viewport" onClick={() => setViewport(true)}>Viewport-height mail</button>
      <button id="fixed-email" onClick={() => { setMode('fixed'); setOpen(true) }}>Fixed-width mail</button>
      <button id="clipped-email" onClick={() => { setMode('clipped'); setOpen(true) }}>Clipped-wrapper mail</button>
    </nav>
    <main style={{ height: 650, overflowY: 'auto' }}>
      {open && mode === 'list' && Array.from({ length: 7 }, (_, i) => {
        const msg: MessageDTO = {
          id: generation * 10 + i, account_id: 1, folder_id: 1, subject: 'Paint fixture',
          from_addr: 'sender@example.test', to_addrs: [], date: 0, flags: [], attachments: [], body_text: 'Plain text',
          // Represents sanitized HTML with an already allowed remote image.
          // The local server holds it until the test explicitly releases it.
          body_html: `<table bgcolor="#ffffff" style="background-color:#ffffff;color:#111111;width:100%"><tbody><tr><td>Message ${generation}-${i} <a href="https://example.test/link">External link</a><blockquote>Quoted text</blockquote><img src="/probe.img?g=${generation}&i=${i}"></td></tr></tbody></table>${viewport && i === 0 ? '<div style="height:100vh">Viewport-dependent section</div>' : ''}`,
        }
        return <section key={msg.id} className="border-b border-edge">
          <header className="px-5 pt-4 text-fg-sub">Sender {i + 1}</header>
          <MessageBody msg={msg} />
        </section>
      })}
      {open && mode === 'fixed' && (
        <section key="fixed-mm" className="border-b border-edge">
          <header className="px-5 pt-4 text-fg-sub">No-Reply Mattermost</header>
          <MessageBody msg={{
            id: 9001, account_id: 1, folder_id: 1, subject: '[Mattermost] New Direct Message',
            from_addr: 'No-Reply Mattermost <mm@example.test>', to_addrs: [], date: 0, flags: [], attachments: [],
            body_text: 'Plain fallback', body_html: MATTERMOST_FIXED_HTML,
          }} />
        </section>
      )}
      {open && mode === 'clipped' && (
        <section key="clipped-wrap" className="border-b border-edge">
          <header className="px-5 pt-4 text-fg-sub">Clipped Wrapper Sender</header>
          <MessageBody msg={{
            id: 9002, account_id: 1, folder_id: 1, subject: 'Clipped fixed-width card',
            from_addr: 'sender@example.test', to_addrs: [], date: 0, flags: [], attachments: [],
            body_text: 'Plain fallback', body_html: CLIPPED_WRAPPER_HTML,
          }} />
        </section>
      )}
    </main>
  </>
}
createRoot(document.getElementById('root')!).render(<App />)

// The same assertions run in Chromium and an actual Wails/WebKitGTK window.
// Only native screenshots need a handshake with the isolated Xvfb launcher.
if (new URLSearchParams(location.search).has('native')) {
  const checkpoint = async (stage: string, evidence: unknown) => {
    await fetch('http://localhost:5186/report', { method: 'POST', body: JSON.stringify({ stage, evidence }) })
  }
  void runTransitionChecks(checkpoint).then(
    evidence => checkpoint('passed', evidence),
    error => checkpoint('failed', { error: String(error), stack: error.stack }),
  )
}
