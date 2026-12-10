/* jshint esversion: 8 */

'use strict'

// Single-flight guard for sage's periodic ticks. wanderTick (region
// transit) and interactTick (walk + OPEN/GET on a chosen object) are
// independent setIntervals; when they overlapped, interact sent its request
// for an object in the region sage had just walked out of, and Elko
// answered "target object ... not found". One shared guard means only one
// tick touches the avatar at a time: a tick that finds the guard held is
// skipped (it runs again on its next interval), and the guard is always
// released in `finally`, so a throw or rejection can't leave it stuck.

function createSingleFlight(onSkip) {
  let holder = null
  return {
    get busy() { return holder !== null },
    get holder() { return holder },
    // Runs fn() if nothing else is running; otherwise skips and resolves
    // undefined. Never rejects: fn's errors are the caller's to catch inside
    // fn (the ticks already do), and anything that escapes is swallowed
    // here rather than becoming an unhandled rejection from a setInterval.
    async run(name, fn) {
      if (holder !== null) {
        if (onSkip) onSkip(name, holder)
        return undefined
      }
      holder = name
      try {
        return await fn()
      } catch (e) {
        return undefined
      } finally {
        holder = null
      }
    },
  }
}

module.exports = { createSingleFlight }
