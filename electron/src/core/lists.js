'use strict';

/** The parts of a setting that is a comma separated list. */
function seedList(seeds) {
  return String(seeds || '')
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean);
}

module.exports = { seedList };
