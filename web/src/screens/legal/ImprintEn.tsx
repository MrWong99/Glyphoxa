import { LegalPage, OperatorValue, Section } from "./LegalPage";
import { OPERATOR, operatorIn } from "./operator";

// The English translation of the Impressum. ImprintDe (Imprint.tsx) is the
// authoritative text; a change there has to be made here too. Section ids are
// the German ones — see PrivacyEn.tsx. "Impressum" stays in the title: it is
// the name §5 DDG visitors look for.

export function ImprintEn() {
  const operator = operatorIn("en", OPERATOR);
  return (
    <LegalPage
      doc="imprint"
      title="Impressum (Legal Notice)"
      lede="Information required by section 5 of the German Digital Services Act (DDG)"
    >
      <Section heading="Service provider" id="diensteanbieter">
        <p>
          <OperatorValue value={operator.legalName} />
          <br />
          <OperatorValue value={operator.street} />
          <br />
          <OperatorValue value={operator.city} />
          <br />
          <OperatorValue value={operator.country} />
        </p>
      </Section>

      <Section heading="Contact" id="kontakt">
        <p>
          Email: <OperatorValue value={operator.email} />
          {operator.phone && (
            <>
              <br />
              Phone: {operator.phone}
            </>
          )}
        </p>
        <p>
          Please send enquiries about this instance, including requests for access or erasure under
          the GDPR, to this address. We usually reply within one month (Art. 12(3) GDPR).
        </p>
      </Section>

      {operator.contentResponsible && (
        <Section
          heading="Responsible for editorial content (section 18(2) MStV)"
          id="redaktionell-verantwortlich-18-abs-2-mstv"
        >
          <p>{operator.contentResponsible}</p>
        </Section>
      )}

      {operator.vatId && (
        <Section heading="VAT identification number" id="umsatzsteuer-identifikationsnummer">
          <p>{operator.vatId} (section 27a of the German VAT Act, UStG)</p>
        </Section>
      )}

      <Section heading="Dispute resolution" id="streitbeilegung">
        <p>
          We are neither obliged nor willing to take part in dispute resolution proceedings before a
          consumer arbitration board (section 36 VSBG).
        </p>
      </Section>

      <Section heading="Liability for content and links" id="haftung-fuer-inhalte-und-links">
        <p>
          As a service provider, we are responsible for our own content on these pages under the
          general laws. For third-party information that is transmitted or stored, the liability
          exemptions of Art. 4 to 6 of Regulation (EU) 2022/2065 (the EU Digital Services Act)
          apply; there is no general obligation to monitor (Art. 8 DSA). The provider of a linked
          external page is always responsible for its content; no legal violations were apparent when
          the links were created. If we become aware of any violations, we will remove such links
          without delay.
        </p>
      </Section>

      <Section heading="This instance" id="diese-instanz">
        <p>
          Glyphoxa is open-source software (
          <a
            href="https://github.com/MrWong99/Glyphoxa"
            target="_blank"
            rel="noreferrer noopener"
          >
            github.com/MrWong99/Glyphoxa
          </a>
          ). Responsibility for <em>this</em> instance — its operation, data and content — lies
          solely with the service provider named above, not with the project or its contributors.
        </p>
      </Section>
    </LegalPage>
  );
}
