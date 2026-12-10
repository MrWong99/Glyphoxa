// Text matching for the things a GM types a name into: the command palette's
// navigation layer and the Table Actions (web/src/actions).

// fold lowercases and strips diacritics, so "ubersicht" finds "Übersicht" and
// "zoe" finds "Zoë".
export function fold(text: string): string {
  return text
    .normalize("NFD")
    .replace(/[̀-ͯ]/g, "")
    .toLowerCase();
}

// matches: every word of the query appears somewhere in the haystack. An empty
// query matches everything (that is how the palette's full "Go to" list shows).
export function matches(query: string, ...haystack: (string | undefined)[]): boolean {
  const words = fold(query).split(/\s+/).filter(Boolean);
  if (words.length === 0) return true;
  const hay = fold(haystack.filter(Boolean).join(" "));
  return words.every((word) => hay.includes(word));
}
