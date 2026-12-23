// Holds back everything in an email body that would fetch from a remote
// host, until the reader asks for it.
//
// Fetching a remote image tells whoever hosts it that this message was
// opened, when, and roughly from where. For mail a stranger sent us that
// is a read receipt nobody agreed to send, which is why every mail client
// defaults it off too.
//
// The CSP cannot do this for us. The console's policy is `img-src * data:
// blob:` and has to be, since an email's images are the email. A srcdoc
// document inherits that policy and cannot narrow it per frame - give the
// frame its own `<meta http-equiv="Content-Security-Policy">` and the
// parent directive still decides.
//
// The body is PARSED, by the browser that will render it. Patterns over
// the text missed what only a parser sees: an entity inside a style, a
// second candidate in a srcset, a quote inside a quoted url().
//
// data: and cid: are left alone. A data URI is bytes already in the
// message and fetches nothing, and emails embed logos that way
// constantly. cid: does not resolve here at all.

const local = (value: string) => /^\s*(data:|cid:)/i.test(value)

// Attributes a browser fetches on sight, on any element. srcdoc is a
// document of its own, with images of its own.
const fetching = new Set([
  'src',
  'srcset',
  'imagesrcset',
  'background',
  'poster',
  'data',
  'srcdoc',
  'lowsrc',
  'dynsrc',
])

// Elements dropped rather than edited: base turns every relative URL into
// a remote one, link and meta can fetch or navigate by themselves, and the
// SVG animations can set an href after the document has loaded.
const dropped = new Set([
  'base',
  'link',
  'meta',
  'animate',
  'animatemotion',
  'animatetransform',
  'set',
])

// Every candidate has to be local. A data URI holds commas, so the list
// cannot be split on them: a URL runs to the next whitespace.
function srcsetIsLocal(value: string): boolean {
  return value
    .split(/\s+/)
    .filter(Boolean)
    .every((token) => local(token) || /^([\d.]+[wxh])?,?$/i.test(token))
}

const escapeAt = /\\(?:([0-9a-f]{1,6})(?:\r\n|\s)?|(\r\n|[\s\S]))/giy
const newline = /[\n\r\f]/

// Reads one CSS escape, giving the character and where it ends.
function cssEscape(css: string, at: number): [string, number] {
  escapeAt.lastIndex = at
  const m = escapeAt.exec(css)
  if (!m) return ['', at + 1]
  if (!m[1]) return [newline.test(m[2]) ? '' : m[2], escapeAt.lastIndex]

  const code = parseInt(m[1], 16)

  return [code > 0 && code <= 0x10ffff ? String.fromCodePoint(code) : '\ufffd', escapeAt.lastIndex]
}

// Reads the string opening at `at`. It ends at its own quote, or at a
// newline, which is where CSS gives up on it.
function cssString(css: string, at: number): [string, number] {
  const quote = css[at]
  let value = ''
  let i = at + 1
  while (i < css.length) {
    if (css[i] === quote) return [value, i + 1]
    if (newline.test(css[i])) return [value, i]
    if (css[i] === '\\') {
      const [ch, end] = cssEscape(css, i)
      value += ch
      i = end
      continue
    }

    value += css[i++]
  }

  return [value, i]
}

// Reads what stands between `url(` and its closing parenthesis.
function cssURL(css: string, at: number): [string, number] {
  let i = at
  while (/\s/.test(css[i] ?? '')) i++

  let value = ''
  if (css[i] === '"' || css[i] === "'") {
    ;[value, i] = cssString(css, i)
  }

  while (i < css.length && css[i] !== ')') {
    if (css[i] === '\\') {
      const [ch, end] = cssEscape(css, i)
      value += ch
      i = end
      continue
    }

    value += css[i++]
  }

  return [value, i + 1]
}

// A string is a URL only in some places - image-set() and @import, or a
// custom property either one reads - so it is judged by its shape. A
// relative one stays on our own origin.
const remoteString = (value: string) =>
  /^\s*(https?:|ftp:|[\\/]{2})/i.test(value.replace(/[\t\n\r]/g, ''))

// Rewrites a stylesheet or a style attribute, returning it unchanged when
// nothing in it is remote. A tokenizer rather than a pattern, because
// `u\72l(` is url( and a quote or a parenthesis may stand inside a string.
function withoutRemoteCSS(css: string): string {
  let out = ''
  let i = 0
  while (i < css.length) {
    if (css.startsWith('/*', i)) {
      const end = css.indexOf('*/', i + 2)
      const stop = end < 0 ? css.length : end + 2
      out += css.slice(i, stop)
      i = stop
      continue
    }

    if (css[i] === '"' || css[i] === "'") {
      const [value, end] = cssString(css, i)
      out += remoteString(value) ? '""' : css.slice(i, end)
      i = end
      continue
    }

    if (!/[-\w\\\u0080-\uffff]/.test(css[i])) {
      out += css[i++]
      continue
    }

    let name = ''
    let j = i
    while (j < css.length && /[-\w\\\u0080-\uffff]/.test(css[j])) {
      if (css[j] === '\\') {
        const [ch, end] = cssEscape(css, j)
        name += ch
        j = end
        continue
      }

      name += css[j++]
    }

    if (css[j] === '(' && /^(url|src)$/i.test(name)) {
      const [value, end] = cssURL(css, j + 1)
      const stays = local(value) || value.trim() === '' || value.trim().startsWith('#')
      out += stays ? css.slice(i, end) : 'none /* blocked */'
      i = end
      continue
    }

    out += css.slice(i, j)
    i = j
  }

  return out
}

// Neutralises one parsed tree in place, reporting whether it had to.
// Nothing is destroyed that the reader could want back: showing images is
// rendering the original body instead.
function strip(root: Document | DocumentFragment): boolean {
  let blocked = false
  for (const el of Array.from(root.querySelectorAll('*'))) {
    const tag = el.localName.toLowerCase()
    const svg = el.namespaceURI === 'http://www.w3.org/2000/svg'
    if (dropped.has(tag) && (tag !== 'meta' || el.hasAttribute('http-equiv'))) {
      // A stylesheet link and a content-type meta fetch no image, so they
      // are no reason to offer loading any.
      if (tag !== 'meta' && tag !== 'link') blocked = true
      el.remove()
      continue
    }

    if (el instanceof HTMLTemplateElement && strip(el.content)) blocked = true

    if (tag === 'style') {
      const css = el.textContent ?? ''
      const clean = withoutRemoteCSS(css)
      if (clean !== css) {
        el.textContent = clean
        blocked = true
      }
    }

    for (const attr of Array.from(el.attributes)) {
      const name = attr.localName.toLowerCase()
      const href = name === 'href' && svg && tag !== 'a'
      if (fetching.has(name) || href) {
        const value = attr.value
        const stays = name.endsWith('srcset')
          ? srcsetIsLocal(value)
          : name !== 'srcdoc' &&
            (local(value) || value.trim() === '' || (href && value.startsWith('#')))
        if (stays) continue

        // data-blocked-src, data-blocked-srcset and so on, which no
        // browser fetches.
        el.removeAttributeNode(attr)
        el.setAttribute(`data-blocked-${name}`, value)
        blocked = true
        continue
      }

      // SVG takes url() in presentation attributes: fill, mask, filter.
      if (name === 'style' || svg) {
        const clean = withoutRemoteCSS(attr.value)
        if (clean !== attr.value) {
          attr.value = clean
          blocked = true
        }
      }
    }
  }

  return blocked
}

function serialize(doc: Document): string {
  const doctype = doc.doctype ? new XMLSerializer().serializeToString(doc.doctype) : ''

  return doctype + doc.documentElement.outerHTML
}

export interface HeldBack {
  html: string
  /** Whether anything was held back, so whether to offer loading it. */
  blocked: boolean
}

/** The body with every remote reference neutralised. */
export function withoutRemoteImages(html: string): HeldBack {
  // Written out and read again until the text is stable. Serialized HTML
  // does not always parse back to the same tree, so a clean tree proves
  // nothing about the string the frame is given.
  let blocked = false
  let text = html
  for (let pass = 0; pass < 6; pass++) {
    const doc = new DOMParser().parseFromString(text, 'text/html')
    const before = serialize(doc)
    blocked = strip(doc) || blocked

    const after = serialize(doc)
    if (after === before) return { html: text, blocked }

    text = after
  }

  // It never settled, which ordinary mail does not do. Shown as text.
  const escaped = html.replace(/&/g, '&amp;').replace(/</g, '&lt;')

  return { html: `<pre>${escaped}</pre>`, blocked: true }
}
