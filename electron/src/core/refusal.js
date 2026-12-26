'use strict';

const { REFUSAL } = require('./kvstore');

/**
 * A write the store would not take, and why.
 *
 * Thrown rather than returned because these are not the ordinary outcome: a
 * compare-and-swap that loses its race still returns null, which is a normal
 * thing for a lock to do. These are configuration or protocol limits, and for
 * a while they were reported to the user as success — the value silently
 * absent, the UI showing nothing at all.
 */
class StoreRefusal extends Error {
  /** detail replaces the usual explanation. */
  constructor(reason, key, detail = '') {
    super(`${key ? `${key}: ` : ''}${detail || StoreRefusal.explain(reason)}`);
    this.name = 'StoreRefusal';
    this.reason = reason;
    this.key = key;
  }

  /** What to tell someone looking at the screen. */
  static explain(reason) {
    switch (reason) {
      case REFUSAL.NOT_REPRESENTABLE:
        return 'not valid text — it holds an unpaired surrogate, which every peer '
          + 'would store as something else';
      case REFUSAL.BINARY_NOT_YET:
        return 'a binary value cannot be stored while nodes that do not encrypt are allowed: they could not read it';
      case REFUSAL.UNSHIPPABLE:
        return 'too large to replicate to any peer — no setting makes a value this big travel';
      case REFUSAL.TOO_LARGE:
        return "larger than this node's configured value limit";
      case REFUSAL.TOO_MANY_KEYS:
        return 'the store is at its configured key limit';
      case REFUSAL.VERSION_MISMATCH:
        return 'the key no longer holds the expected version';
      case REFUSAL.IMPLAUSIBLE_VERSION:
        return 'its version or timestamps are not integers this protocol can carry';
      case REFUSAL.WRONG_TYPE:
        return 'it holds a value of another type; delete it first';
      case REFUSAL.BAD_TYPED_STATE:
        return 'not a valid state for its type';
      case REFUSAL.COUNT_OVERFLOW:
        return 'the counter is at the largest value the protocol can carry';
      case REFUSAL.TYPED_TTL:
        return 'a counter, a set or a map cannot expire';
      case REFUSAL.NO_MAPS:
        return "a peer's version has no maps yet, so it would never hold this one; update it first";
      case REFUSAL.NOT_APPROVED:
        return 'this node may not write: it is waiting for an administrator to approve it';
      case REFUSAL.READ_ONLY_MEMBER:
        return 'this node may not write: it is a read-only member';
      case REFUSAL.REMOVED_MEMBER:
        return 'this node may not write: an administrator removed it';
      case REFUSAL.UNPROVEN:
        return 'no member signed it';
      case REFUSAL.BARRED:
        return 'the member who signed it may not change this key';
      case REFUSAL.PRIVATE_TYPED:
        return 'values are private here, and a counter, a set or a map cannot be';
      case REFUSAL.NO_PRIVATE_KEY:
        return 'the rule that makes it private has no key to encrypt it with';
      case REFUSAL.LOCKED:
        return 'it is encrypted with a key this node does not have';
      case REFUSAL.CLOCK_EXHAUSTED:
        return 'the version counter is exhausted';
      default:
        return 'refused by the store';
    }
  }
}

module.exports = { StoreRefusal };
