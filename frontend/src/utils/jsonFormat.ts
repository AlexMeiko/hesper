export type JsonFormatResult =
  | { ok: true; text: string }
  | { ok: false; error: string }

function isHexDigit(code: number): boolean {
  return (
    (code >= 48 && code <= 57) || // 0-9
    (code >= 65 && code <= 70) || // A-F
    (code >= 97 && code <= 102) // a-f
  )
}

function isDigit(code: number): boolean {
  return code >= 48 && code <= 57
}

function isWhitespace(code: number): boolean {
  return code === 32 || code === 9 || code === 10 || code === 13
}

/**
 * Lossless RFC 8259 lexical JSON formatter & minifier.
 * NEVER uses JSON.parse / JSON.stringify / Number() so 64-bit integers (e.g. 9007199254740993),
 * trailing-zero decimals (e.g. 10.00), string escape sequences (e.g. \/ and \u003c), and exact
 * object key order are preserved verbatim; ONLY whitespace outside string literals changes.
 */
function transformJsonLossless(input: string, pretty: boolean, indentSize: number): JsonFormatResult {
  const len = input.length
  let pos = 0
  const out: string[] = []
  const indentUnit = ' '.repeat(Math.max(0, indentSize))

  function skipWs() {
    while (pos < len && isWhitespace(input.charCodeAt(pos))) {
      pos++
    }
  }

  function fail(msg: string): never {
    throw new Error(msg)
  }

  function scanString(): string {
    const start = pos
    if (input.charCodeAt(pos) !== 34) {
      fail('期望字符串起始引号')
    }
    pos++
    while (pos < len) {
      const ch = input.charCodeAt(pos)
      if (ch === 34) {
        pos++
        return input.slice(start, pos)
      }
      if (ch < 0x20) {
        fail('字符串中包含未转义控制字符')
      }
      if (ch === 92) {
        // backslash escape
        pos++
        if (pos >= len) fail('字符串转义不完整')
        const esc = input.charCodeAt(pos)
        if (
          esc === 34 || // "
          esc === 92 || // \
          esc === 47 || // /
          esc === 98 || // b
          esc === 102 || // f
          esc === 110 || // n
          esc === 114 || // r
          esc === 116 // t
        ) {
          pos++
        } else if (esc === 117) {
          // \uXXXX
          if (pos + 4 >= len) fail('Unicode 转义序列不完整')
          for (let i = 1; i <= 4; i++) {
            if (!isHexDigit(input.charCodeAt(pos + i))) {
              fail('无效的 Unicode 转义序列')
            }
          }
          pos += 5
        } else {
          fail('无效的 JSON 转义字符')
        }
      } else {
        pos++
      }
    }
    fail('字符串缺少闭合引号')
  }

  function scanNumber(): string {
    const start = pos
    if (input.charCodeAt(pos) === 45) {
      // -
      pos++
      if (pos >= len) fail('无效数字')
    }
    const first = input.charCodeAt(pos)
    if (first === 48) {
      // 0
      pos++
      if (pos < len && isDigit(input.charCodeAt(pos))) {
        fail('数字不允许前导零')
      }
    } else if (first >= 49 && first <= 57) {
      pos++
      while (pos < len && isDigit(input.charCodeAt(pos))) {
        pos++
      }
    } else {
      fail('无效数字')
    }

    if (pos < len && input.charCodeAt(pos) === 46) {
      // .
      pos++
      if (pos >= len || !isDigit(input.charCodeAt(pos))) {
        fail('小数点后必须包含数字')
      }
      while (pos < len && isDigit(input.charCodeAt(pos))) {
        pos++
      }
    }

    if (pos < len && (input.charCodeAt(pos) === 101 || input.charCodeAt(pos) === 69)) {
      // e / E
      pos++
      if (pos < len && (input.charCodeAt(pos) === 43 || input.charCodeAt(pos) === 45)) {
        pos++
      }
      if (pos >= len || !isDigit(input.charCodeAt(pos))) {
        fail('指数部分缺少数字')
      }
      while (pos < len && isDigit(input.charCodeAt(pos))) {
        pos++
      }
    }

    return input.slice(start, pos)
  }

  function parseValue(depth: number) {
    skipWs()
    if (pos >= len) fail('意外的 JSON 结束')
    const ch = input.charCodeAt(pos)
    if (ch === 123) {
      parseObject(depth)
      return
    }
    if (ch === 91) {
      parseArray(depth)
      return
    }
    if (ch === 34) {
      out.push(scanString())
      return
    }
    if (ch === 45 || isDigit(ch)) {
      out.push(scanNumber())
      return
    }
    if (input.startsWith('true', pos)) {
      out.push('true')
      pos += 4
      return
    }
    if (input.startsWith('false', pos)) {
      out.push('false')
      pos += 5
      return
    }
    if (input.startsWith('null', pos)) {
      out.push('null')
      pos += 4
      return
    }
    fail('无效的 JSON 语法')
  }

  function parseObject(depth: number) {
    pos++ // '{'
    skipWs()
    if (pos < len && input.charCodeAt(pos) === 125) {
      pos++
      out.push('{}')
      return
    }
    out.push('{')
    const childIndent = pretty ? `\n${indentUnit.repeat(depth + 1)}` : ''
    const closeIndent = pretty ? `\n${indentUnit.repeat(depth)}` : ''

    let first = true
    while (pos < len) {
      skipWs()
      if (!first) {
        if (input.charCodeAt(pos) !== 44) fail('对象成员间缺少逗号')
        pos++
        out.push(',')
        skipWs()
      }
      first = false
      if (pretty) out.push(childIndent)
      if (pos >= len || input.charCodeAt(pos) !== 34) fail('对象键必须为字符串')
      out.push(scanString())
      skipWs()
      if (pos >= len || input.charCodeAt(pos) !== 58) fail('对象键值间缺少冒号')
      pos++
      out.push(pretty ? ': ' : ':')
      parseValue(depth + 1)
      skipWs()
      if (pos < len && input.charCodeAt(pos) === 125) {
        pos++
        if (pretty) out.push(closeIndent)
        out.push('}')
        return
      }
    }
    fail('对象缺少闭合花括号')
  }

  function parseArray(depth: number) {
    pos++ // '['
    skipWs()
    if (pos < len && input.charCodeAt(pos) === 93) {
      pos++
      out.push('[]')
      return
    }
    out.push('[')
    const childIndent = pretty ? `\n${indentUnit.repeat(depth + 1)}` : ''
    const closeIndent = pretty ? `\n${indentUnit.repeat(depth)}` : ''

    let first = true
    while (pos < len) {
      skipWs()
      if (!first) {
        if (input.charCodeAt(pos) !== 44) fail('数组元素间缺少逗号')
        pos++
        out.push(',')
        skipWs()
      }
      first = false
      if (pretty) out.push(childIndent)
      parseValue(depth + 1)
      skipWs()
      if (pos < len && input.charCodeAt(pos) === 93) {
        pos++
        if (pretty) out.push(closeIndent)
        out.push(']')
        return
      }
    }
    fail('数组缺少闭合方括号')
  }

  try {
    parseValue(0)
    skipWs()
    if (pos !== len) {
      return { ok: false, error: 'JSON 末尾包含多余字符' }
    }
    return { ok: true, text: out.join('') }
  } catch (err) {
    return { ok: false, error: err instanceof Error ? err.message : 'JSON 语法无效' }
  }
}

export function formatJsonLossless(input: string, indentSize = 2): JsonFormatResult {
  return transformJsonLossless(input, true, indentSize)
}

export function minifyJsonLossless(input: string): JsonFormatResult {
  return transformJsonLossless(input, false, 0)
}

export function tryFormatJsonLossless(input: string, indentSize = 2): string {
  const res = formatJsonLossless(input, indentSize)
  return res.ok ? res.text : input
}
