import { describe, expect, test } from 'vitest'
import { formatServerAddress, parseServerAddress } from './InstanceServerInfoService'

const tailnetHost = 'fd7a:115c:a1e0::1'

describe('parseServerAddress', () => {
  test.each([
    tailnetHost,
    'fd7a:115c:a1e0::25565',
    '::1',
    '::ffff:100.64.0.1',
  ])('preserves the complete bare IPv6 host %s without inventing a port', (host) => {
    expect(parseServerAddress(host)).toEqual({ host, port: undefined })
  })

  test.each([
    [`[${tailnetHost}]`, tailnetHost, undefined],
    [`[${tailnetHost}]:25565`, tailnetHost, 25565],
    [`[${tailnetHost}]:25566`, tailnetHost, 25566],
    ['minecraft.example.ts.net', 'minecraft.example.ts.net', undefined],
    ['minecraft.example.ts.net:25566', 'minecraft.example.ts.net', 25566],
    ['100.64.0.10', '100.64.0.10', undefined],
    ['100.64.0.10:25566', '100.64.0.10', 25566],
  ] as const)('parses %s into its host and optional port', (input, host, port) => {
    expect(parseServerAddress(input)).toEqual({ host, port })
  })

  test('keeps the existing empty-input and surrounding-whitespace behavior', () => {
    expect(parseServerAddress('   ')).toBeUndefined()
    expect(parseServerAddress(`  [${tailnetHost}]:25566  `)).toEqual({ host: tailnetHost, port: 25566 })
  })
})

describe('formatServerAddress', () => {
  test('keeps an empty server host empty even when a non-default port is supplied', () => {
    expect(formatServerAddress({ host: '', port: 25566 })).toBe('')
  })

  test.each([
    [tailnetHost, undefined, `[${tailnetHost}]`],
    [tailnetHost, 25565, `[${tailnetHost}]`],
    [tailnetHost, 25566, `[${tailnetHost}]:25566`],
    [`[${tailnetHost}]`, undefined, `[${tailnetHost}]`],
    [`[${tailnetHost}]`, 25565, `[${tailnetHost}]`],
    [`[${tailnetHost}]`, 25566, `[${tailnetHost}]:25566`],
    ['minecraft.example.ts.net', undefined, 'minecraft.example.ts.net'],
    ['minecraft.example.ts.net', 25565, 'minecraft.example.ts.net'],
    ['minecraft.example.ts.net', 25566, 'minecraft.example.ts.net:25566'],
    ['100.64.0.10', undefined, '100.64.0.10'],
    ['100.64.0.10', 25565, '100.64.0.10'],
    ['100.64.0.10', 25566, '100.64.0.10:25566'],
  ] as const)('formats %s at port %s without ambiguous or duplicate brackets', (host, port, expected) => {
    const formatted = formatServerAddress({ host, port })
    expect(formatted).toBe(expected)
    expect(parseServerAddress(formatted)).toEqual({
      host: host.replace(/^\[|\]$/g, ''),
      port: port === 25565 ? undefined : port,
    })
  })
})
