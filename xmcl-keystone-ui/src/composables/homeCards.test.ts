import { describe, expect, it } from 'vitest'
import { CardType, type CardDescriptor, reorderCardIds, resolveHomeCardPreferences, updateInstanceState } from './homeCards'

describe('reorderCardIds', () => {
  it('inserts a card before the hovered card when moving down', () => {
    expect(reorderCardIds(['a', 'b', 'c'], 'a', 'c')).toEqual(['b', 'a', 'c'])
  })

  it('inserts a card before the hovered card when moving up', () => {
    expect(reorderCardIds(['a', 'b', 'c'], 'c', 'a')).toEqual(['c', 'a', 'b'])
  })

  it('preserves the original array for invalid moves', () => {
    const ids = ['a', 'b']
    expect(reorderCardIds(ids, 'missing', 'b')).toBe(ids)
    expect(reorderCardIds(ids, 'a', 'a')).toBe(ids)
  })
})

describe('resolveHomeCardPreferences', () => {
  const host = 'fd7a:115c:a1e0::1'
  const defaultId = `${CardType.Server}@[${host}]`
  const customId = `${CardType.Server}@[${host}]:25566`
  const oldDefaultId = `${CardType.Server}@${host}`
  const oldCustomId = `${CardType.Server}@${host}:25566`
  const serverCard = (id: string): CardDescriptor => ({ id, type: CardType.Server, label: 'Private server' })

  it.each([
    [defaultId, oldDefaultId, false],
    [defaultId, oldDefaultId, true],
    [customId, oldCustomId, false],
    [customId, oldCustomId, true],
  ] as const)('restores %s from %s when hidden is %s', (id, legacyId, hidden) => {
    const states = { [legacyId]: { hidden } }
    const resolved = resolveHomeCardPreferences([serverCard(id)], states, [])
    expect(resolved.states[id]).toEqual({ hidden })
    expect(states).toEqual({ [legacyId]: { hidden } })
    expect(resolved.states[legacyId]).toEqual({ hidden })
  })

  it('restores default and non-default IPv6 order using canonical connection addresses', () => {
    const cards = [serverCard(defaultId), serverCard(customId)]
    const order = ['0', oldCustomId, oldDefaultId]
    const resolved = resolveHomeCardPreferences(cards, {}, order)
    expect(resolved.order).toEqual(['0', customId, defaultId])
    expect(order).toEqual(['0', oldCustomId, oldDefaultId])
    expect(cards.map(card => card.id)).toEqual([defaultId, customId])
    expect(reorderCardIds(resolved.order, defaultId, '0')).toEqual([defaultId, '0', customId])
  })

  it.each([true, false])('prefers explicit canonical visibility %s over the old key', (hidden) => {
    const resolved = resolveHomeCardPreferences([serverCard(defaultId)], {
      [oldDefaultId]: { hidden: !hidden },
      [defaultId]: { hidden },
    }, [])
    expect(resolved.states[defaultId]).toEqual({ hidden })
  })

  it('does not replace an explicit empty canonical preference with a legacy value', () => {
    const resolved = resolveHomeCardPreferences([serverCard(defaultId)], {
      [oldDefaultId]: { hidden: false },
      [defaultId]: {},
    }, [])
    expect(resolved.states[defaultId]).toEqual({})
  })

  it('keeps the canonical order position when both key formats exist', () => {
    const order = [oldCustomId, '0', customId, oldDefaultId, defaultId, 'unknown']
    expect(resolveHomeCardPreferences([serverCard(defaultId), serverCard(customId)], {}, order).order)
      .toEqual(['0', customId, defaultId, 'unknown'])
  })

  it('preserves domain, IPv4, world, singleton and unknown keys without interpreting them', () => {
    const cards = [
      serverCard(`${CardType.Server}@minecraft.example.ts.net:25566`),
      serverCard(`${CardType.Server}@100.64.0.10`),
      { id: `${CardType.World}@world:25566`, type: CardType.World, label: 'World' },
      { id: '0', type: CardType.Mod, label: 'Mods' },
    ]
    const unknown = `${CardType.Server}@fd7a:115c:a1e0::2:25566`
    const order = [cards[2].id, unknown, cards[0].id, cards[3].id, cards[1].id, 'unknown']
    const states = Object.fromEntries(order.map(id => [id, { hidden: false }]))
    const resolved = resolveHomeCardPreferences(cards, states, order)
    expect(resolved.states).toEqual(states)
    expect(resolved.order).toEqual(order)
  })

  it.each([
    [defaultId, oldDefaultId],
    [customId, oldCustomId],
  ])('retains grid visibility and every breakpoint layout for %s', (id, legacyId) => {
    const legacyMeta = {
      hidden: false,
      layout: {
        lg: { x: 3, y: 11, w: 3, h: 5 },
        xs: { x: 0, y: 21, w: 2, h: 5 },
      },
    }
    const states = { [legacyId]: legacyMeta }
    const resolved = resolveHomeCardPreferences([serverCard(id)], states, [])
    expect(resolved.states[id]).toEqual(legacyMeta)
    const nextState = {
      ...resolved.states,
      [id]: { ...resolved.states[id], layout: { ...resolved.states[id].layout, lg: { x: 6, y: 9, w: 4, h: 6 } } },
    }
    const reloaded = resolveHomeCardPreferences([serverCard(id)], nextState, [])
    expect(reloaded.states[id]).toEqual({
      hidden: false,
      layout: { lg: { x: 6, y: 9, w: 4, h: 6 }, xs: legacyMeta.layout.xs },
    })
    expect(states).toEqual({ [legacyId]: legacyMeta })
  })

  it('prefers canonical grid metadata over legacy visibility and geometry', () => {
    const canonicalMeta = { hidden: true, layout: { lg: { x: 0, y: 3, w: 4, h: 7 } } }
    const resolved = resolveHomeCardPreferences([serverCard(customId)], {
      [oldCustomId]: { hidden: false, layout: { lg: { x: 3, y: 11, w: 3, h: 5 } } },
      [customId]: canonicalMeta,
    }, [])
    expect(resolved.states[customId]).toEqual(canonicalMeta)
  })

  it('does not guess when two known IPv6 servers share an ambiguous legacy key', () => {
    const explicitPort = `${CardType.Server}@[${host}]:2556`
    const hostEndingInPortDigits = `${CardType.Server}@[${host}:2556]`
    const ambiguous = `${CardType.Server}@${host}:2556`
    const states = { [ambiguous]: { hidden: false } }
    const resolved = resolveHomeCardPreferences([
      serverCard(explicitPort), serverCard(hostEndingInPortDigits),
    ], states, [ambiguous])
    expect(resolved.states).toEqual(states)
    expect(resolved.states[explicitPort]).toBeUndefined()
    expect(resolved.states[hostEndingInPortDigits]).toBeUndefined()
    expect(resolved.order).toEqual([ambiguous])
  })
})

describe('updateInstanceState', () => {
  it('updates only the selected instance', () => {
    const states = {
      first: { hidden: false },
      second: { hidden: true },
    }

    expect(updateInstanceState(states, 'first', (current) => ({ hidden: !current?.hidden }))).toEqual({
      first: { hidden: true },
      second: { hidden: true },
    })
  })
})
