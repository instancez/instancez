import test from 'node:test'
import assert from 'node:assert/strict'
import { knob } from './util.mjs'

const withK = (v, fn) => {
  process.env.K = v
  try {
    return fn()
  } finally {
    delete process.env.K
  }
}

test('knob parses Go durations', () => {
  assert.equal(withK('3s', () => knob('K', 9)), 3)
  assert.equal(withK('500ms', () => knob('K', 9)), 0.5)
  assert.equal(withK('1m30s', () => knob('K', 9)), 90)
  assert.equal(withK('.5s', () => knob('K', 9)), 0.5)
  assert.equal(withK('+2h', () => knob('K', 9)), 7200)
  assert.equal(withK('250us', () => knob('K', 9)), 0.00025)
  assert.equal(withK('0', () => knob('K', 9)), 0)
  assert.equal(withK('2µs', () => knob('K', 9)), 0.000002)
})

test('knob falls back on unset or empty', () => {
  assert.equal(knob('NOPE_UNSET', 9), 9)
  assert.equal(withK('', () => knob('K', 9)), 9)
})

test('knob rejects negatives like EnvDur', () => {
  assert.throws(() => withK('-1s', () => knob('K', 9)), /negative/)
})

test('knob rejects garbage', () => {
  for (const v of ['bad', '3', '3x', 's', '1m 30s']) assert.throws(() => withK(v, () => knob('K', 9)), /bad duration/, v)
})
