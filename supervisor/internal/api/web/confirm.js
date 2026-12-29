// The deliberate step between seeing a request and approving it. A review belongs to one request for its
// whole life: its content is a copy, and when the request ends the review can only be closed.

// How long a review must have been open. The server insists on slightly less.
export const READ_MS = 1200;

export class Review {
  #opened; #pressed = false; #covered; #sent = false; #read = false;

  /** covered: the mouse was already where Approve appeared, so it must leave before it can press. */
  constructor(approval, confirm, now, covered = false) {
    this.approval = Object.freeze({ ...approval });
    this.confirm = confirm;
    this.#opened = now;
    this.#covered = covered;
  }

  /** "open", "expired" or "gone", given the requests that are pending now. */
  status(pending, clock) {
    if (clock >= new Date(this.approval.expires_at).getTime()) return "expired";
    return pending.some((a) => a.id === this.approval.id && a.digest === this.approval.digest) ? "open" : "gone";
  }

  /** An approval is on its way, so the request ending is expected. */
  get sent() { return this.#sent; }

  /** The end of the request has been on screen. */
  end() { this.#read = true; }
  get read() { return this.#read; }

  ready(now) { return this.#read && !this.#sent && !this.#covered && now - this.#opened >= READ_MS; }
  wait(now) { return Math.max(0, READ_MS - (now - this.#opened)); }

  left() { this.#covered = false; }

  /** The layout moved, so Approve may have moved too: start over. */
  moved(now) { this.#opened = now; this.#pressed = false; }

  /** A mouse, finger or key went down on Approve. Repeats of a held key do not count. */
  press(now, repeat = false) { this.#pressed = !repeat && this.ready(now); return this.#pressed; }

  /** The click that follows a press. It is accepted once, and only when its press was. */
  take(now) {
    const ok = this.#pressed && this.ready(now);
    this.#pressed = false;
    if (ok) this.#sent = true;
    return ok;
  }

  /** The server refused, and the request is still pending: allow another try after another read. */
  retry(confirm, now) { this.confirm = confirm; this.#sent = false; this.moved(now); }
}
