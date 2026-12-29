import { Children, Fragment, isValidElement, useId, type ReactNode } from "react";
import { Dices } from "lucide-react";

import { LegalFooter } from "@/components/LegalFooter";
import { LanguageSwitcher } from "@/components/LanguageSwitcher";
import { useI18n, type MessageKey } from "@/i18n";
import { useDocumentTitle } from "@/lib/useDocumentTitle";
import { useScrollToHash } from "@/lib/useScrollToHash";
import { OPERATOR, isPlaceholder, operatorIn, operatorTodos } from "./operator";

import "./legal.css";

// The shared chrome of the three legal pages (#518): Impressum,
// Datenschutzerklärung and Nutzungsbedingungen. They are plain static documents
// served UNAUTHENTICATED — a visitor who has not signed in (and a player who
// never will) must be able to read them, which is the whole point of the footer
// that links here from every screen.
//
// No app shell, no AuthGate, no RPCs: these pages must render even when the
// backend is unhappy.
//
// Around the document: the brand (back to the start page), the display
// language, the three documents cross-linked with the open one marked, a
// one-line notice that the German text is authoritative (when the page shows
// the English translation), and a list of the document's sections.
// The sections carry stable ids derived from their German headings, so a link into a
// document (#speicherdauer) survives renumbering, and a page opened from such
// a link opens at that section (useScrollToHash).

/** The three documents, in the order the footer names them. */
export type LegalDoc = "imprint" | "privacy" | "terms";

const DOCS: { doc: LegalDoc; href: string; name: MessageKey }[] = [
  { doc: "imprint", href: "/imprint", name: "components.legalImprint" },
  { doc: "privacy", href: "/privacy", name: "components.legalPrivacyPolicy" },
  { doc: "terms", href: "/terms", name: "components.legalTerms" },
];

export function LegalPage({
  doc,
  title,
  lede,
  children,
}: {
  doc: LegalDoc;
  title: string;
  lede?: string;
  children: ReactNode;
}) {
  // The document arrives in the display language (each page picks its German
  // original or its English translation), so everything here follows `lang` —
  // except the operator TODO banner, which is German like the fields it names.
  const { t, lang } = useI18n();
  const todos = operatorTodos();
  useDocumentTitle(title);
  useScrollToHash();
  const sections = collectSections(children);
  const tocId = useId();

  return (
    <div className="gx-legal">
      <article className="gx-legal__doc">
        <div className="gx-legal__bar">
          <a className="gx-legal__brand" href="/" aria-label={t("auth.legalHome")}>
            <span className="gx-legal__sigil" aria-hidden="true">
              <Dices size={17} />
            </span>
            <span className="gx-gradient-text">Glyphoxa</span>
          </a>
          <LanguageSwitcher className="gx-legal__lang" />
        </div>

        <nav className="gx-legal__docs" aria-label={t("auth.legalDocsNav")}>
          {DOCS.map((d) => (
            <a key={d.doc} href={d.href} aria-current={d.doc === doc ? "page" : undefined}>
              {t(d.name)}
            </a>
          ))}
        </nav>

        {lang !== "de" && <p className="gx-legal__notice">{t("auth.legalGermanNotice")}</p>}

        <h1 className="gx-legal__title" lang={lang}>
          {title}
        </h1>
        {lede && (
          <p className="gx-legal__lede" lang={lang}>
            {lede}
          </p>
        )}

        {todos.length > 0 && (
          <p className="gx-legal__todo" role="alert" lang="de">
            <strong>Hinweis an den Betreiber:</strong> Diese Seite enthält noch
            unausgefüllte Platzhalter ({todos.join(", ")}). Sie müssen ausgefüllt werden,
            bevor die Instanz öffentlich erreichbar ist — siehe
            <code> web/src/screens/legal/operator.ts</code> und
            <code> docs/deploy/legal-pages.md</code>.
          </p>
        )}

        <p className="gx-legal__updated">
          {t("auth.legalUpdatedLabel")} <OperatorValue value={operatorIn(lang, OPERATOR).lastUpdated} />
        </p>

        <div className="gx-legal__layout">
          {sections.length > 1 && (
            <nav className="gx-legal__toc" aria-labelledby={tocId} lang={lang}>
              <p className="gx-legal__toc-title" id={tocId}>
                {t("auth.legalContents")}
              </p>
              <ol>
                {sections.map((s) => (
                  <li key={s.id}>
                    <a href={`#${s.id}`}>{s.heading}</a>
                  </li>
                ))}
              </ol>
            </nav>
          )}

          <div className="gx-legal__body" lang={lang}>
            {children}
          </div>
        </div>

        <LegalFooter className="gx-legal__footer" />
      </article>
    </div>
  );
}

/**
 * OperatorValue renders one operator-supplied field, marking it visibly when it
 * is still a template placeholder — an unfilled Impressum should look wrong,
 * not merely read wrong.
 */
export function OperatorValue({ value }: { value: string }) {
  if (isPlaceholder(value)) {
    return <span className="gx-legal__placeholder">{value}</span>;
  }
  return <>{value}</>;
}

/**
 * sectionId turns a heading into the section's anchor: German letters spelled
 * out (ä → ae, ß → ss), the leading number dropped ("7. Speicherdauer" →
 * "speicherdauer"), everything else that is not a letter or digit folded into
 * single hyphens. Derived from the words, so a renumbered section keeps its
 * address.
 */
export function sectionId(heading: string): string {
  return heading
    .toLowerCase()
    .replace(/ä/g, "ae")
    .replace(/ö/g, "oe")
    .replace(/ü/g, "ue")
    .replace(/ß/g, "ss")
    .normalize("NFD")
    .replace(/[̀-ͯ]/g, "")
    .replace(/^\s*\d+\.\s*/, "")
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "");
}

/** Section is one numbered block of a legal document. */
export function Section({ heading, id, children }: { heading: string; id?: string; children: ReactNode }) {
  return (
    <section className="gx-legal__section" id={id ?? sectionId(heading)}>
      <h2>{heading}</h2>
      {children}
    </section>
  );
}

// collectSections finds the document's Sections among the page's children —
// directly, or inside fragments and conditionals (the Impressum shows some only
// when the operator filled the field) — in document order. That is how the
// contents list is in the very first render, not patched in after mount.
function collectSections(children: ReactNode): { id: string; heading: string }[] {
  const found: { id: string; heading: string }[] = [];
  const walk = (nodes: ReactNode) => {
    Children.forEach(nodes, (node) => {
      if (!isValidElement(node)) return;
      if (node.type === Section) {
        const props = node.props as { heading: string; id?: string };
        found.push({ id: props.id ?? sectionId(props.heading), heading: props.heading });
      } else if (node.type === Fragment) {
        walk((node.props as { children?: ReactNode }).children);
      }
    });
  };
  walk(children);
  return found;
}
