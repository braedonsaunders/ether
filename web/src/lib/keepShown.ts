let shown = true;

/** From the server's bootstrap. Without a word from it Keep is shown. */
export function setKeepShown(keep: boolean | undefined) {
  shown = keep !== false;
}

/**
 * Whether the console shows Keep and what came with it. It does so only where Keep is switched
 * on, which nothing here offers yet: `PUT /config/keep` does it.
 */
export const keepShown = () => shown;
