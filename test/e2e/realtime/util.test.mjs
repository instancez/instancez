import test from 'node:test'
import assert from 'node:assert/strict'
import { knob } from './util.mjs'

test('knob parses Go durations', () => {
  assert.equal(knob({ K: '3s' }, 'K', 9), 3)
  assert.equal(knob({ K: '500ms' }, 'K', 9), 0.5)
  assert.equal(knob({ K: '1m30s' }, 'K', 9), 90)
  assert.equal(knob({ K: '.5s' }, 'K', 9), 0.5)
  assert.equal(knob({ K: '+2h' }, 'K', 9), 7200)
  assert.equal(knob({ K: '250us' }, 'K', 9), 0.00025)
  assert.equal(knob({ K: '0' }, 'K', 9), 0)
  assert.equal(knob({ K: '2µs' }, 'K', 9), 0.000002)
})

test('knob falls back on unset or empty', () => {
  assert.equal(knob({}, 'NOPE_UNSET', 9), 9)
  assert.equal(knob({ K: '' }, 'K', 9), 9)
})

test('knob rejects negatives like EnvDur', () => {
  assert.throws(() => knob({ K: '-1s' }, 'K', 9), /negative/)
})

test('knob rejects garbage', () => {
  for (const v of ['bad', '3', '3x', 's', '1m 30s']) assert.throws(() => knob({ K: v }, 'K', 9), /bad duration/, v)
})
