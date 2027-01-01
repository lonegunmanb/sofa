import { beforeEach, describe, expect, it } from 'vitest'

describe('localStorage test shim', () => {
  beforeEach(() => {
    localStorage.clear()
  })

  it('supports deterministic get, set, remove, and clear operations in memory', () => {
    expect(localStorage.getItem('missing')).toBeNull()

    localStorage.setItem('theme', 'dark')
    localStorage.setItem('count', '2')
    expect(localStorage.getItem('theme')).toBe('dark')
    expect(localStorage.getItem('count')).toBe('2')

    localStorage.setItem('theme', 'light')
    expect(localStorage.getItem('theme')).toBe('light')

    localStorage.removeItem('theme')
    expect(localStorage.getItem('theme')).toBeNull()
    expect(localStorage.getItem('count')).toBe('2')

    localStorage.clear()
    expect(localStorage.length).toBe(0)
    expect(localStorage.getItem('count')).toBeNull()
  })
})
