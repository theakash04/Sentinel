// Where the watchdog keeps its state: one JSON document, as in Go
// (watchdog/internal/store).

export interface Saved {
  data: string;
  version: string;
}

export interface Store {
  /** The document, or null if there is none yet. */
  load(): Promise<Saved | null>;
  /**
   * Replaces the document that was loaded with this version (null = there was
   * none). Returns false if that is no longer the current one: someone else
   * saved first. So any number of instances can share a store without locks.
   */
  save(data: string, version: string | null): Promise<boolean>;
}
