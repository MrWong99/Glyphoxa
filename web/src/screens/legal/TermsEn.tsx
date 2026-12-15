import { LegalPage, OperatorValue, Section } from "./LegalPage";
import { OPERATOR, operatorIn } from "./operator";

// The English translation of the Nutzungsbedingungen. TermsDe (Terms.tsx) is the
// authoritative text; a change there has to be made here too. Section ids are
// the German ones — see PrivacyEn.tsx.

export function TermsEn() {
  const operator = operatorIn("en", OPERATOR);
  return (
    <LegalPage
      doc="terms"
      title="Terms of Use"
      lede="The ground rules for this instance — please read them before you sign in."
    >
      <Section heading="1. What this service is" id="was-dieser-dienst-ist">
        <p>
          Glyphoxa gives the non-player characters of a tabletop role-playing campaign a voice in
          a Discord voice channel and builds a searchable campaign memory from the sessions. This
          instance is operated by <OperatorValue value={operator.legalName} /> and is in{" "}
          <strong>open beta</strong>: features may change or fail, and there is no entitlement to
          availability or to the preservation of stored content. Keep your own notes or copies of
          anything that matters to you; you can request a copy of your stored data from the
          operator (Art. 15 GDPR).
        </p>
      </Section>

      <Section heading="2. Account" id="konto">
        <p>
          You need a Discord account to use the service; Discord's terms apply in addition. You are
          responsible for the activity under your account. The service is not directed at children
          under 16.
        </p>
      </Section>

      <Section heading="3. Rules of use" id="regeln-fuer-die-nutzung">
        <p>The following in particular is prohibited:</p>
        <ul>
          <li>
            unlawful content, harassment, hate speech, sexualised depictions of minors, and content
            that infringes the rights of others;
          </li>
          <li>
            recording or transcribing conversations in which participants have objected to it — the
            GM is responsible for making sure their table has been told about the transcription (see
            the Privacy Policy);
          </li>
          <li>
            uploading other people's personal data without their knowledge, and passing on
            recordings without the consent of the people recorded;
          </li>
          <li>
            automated mass use, load testing, circumventing limits, or reselling this instance's
            computing capacity;
          </li>
          <li>
            attempting to break into other people's accounts or campaigns or into the
            infrastructure, and circumventing access restrictions.
          </li>
        </ul>
      </Section>

      <Section heading="4. Costs and access keys" id="kosten-und-zugangsschluessel">
        <p>
          The beta is free of charge. Using external AI providers does cost money, however:
          depending on your plan, you use a limited trial allowance paid for by the operator or add
          your own access keys (BYOK). You are liable yourself for costs incurred with the
          providers through your own keys; an optional spending limit per voice session helps you
          keep them in check. Once the trial allowance is used up, the features concerned are
          paused.
        </p>
      </Section>

      <Section heading="5. Your content" id="ihre-inhalte">
        <p>
          Your campaign content belongs to you. You grant the operator only the rights needed to run
          the service: to store it, process it, and send it to the providers used to deliver the
          features (see the Privacy Policy). Content is not used to train AI models of the operator
          and is not sold to third parties.
        </p>
      </Section>

      <Section heading="6. Suspension and termination" id="sperrung-und-beendigung">
        <p>
          If you breach these terms, your access may be suspended — without prior notice in serious
          cases. You can delete your campaigns yourself at any time, and you can ask the operator to
          delete your account at any time. This instance may be shut down; we will try to announce
          this with reasonable notice so that you can request a copy of your data and save your
          content.
        </p>
      </Section>

      <Section heading="7. Liability" id="haftung">
        <p>
          The service is provided without any warranty of availability or of the accuracy of
          AI-generated output. The operator's liability is governed by the statutory provisions; for
          breaches of duty caused by slight negligence, the operator is liable only where an
          essential contractual obligation has been breached, and only up to the foreseeable damage
          typical for this type of contract. Liability for damage arising from injury to life, body
          or health and liability under the German Product Liability Act (Produkthaftungsgesetz)
          remain unaffected.
        </p>
      </Section>

      <Section heading="8. Contact and changes" id="kontakt-und-aenderungen">
        <p>
          Questions and reports: <OperatorValue value={operator.email} />. These terms may be
          amended; the version published here applies from the time it is published. We announce
          material changes within the service.
        </p>
      </Section>
    </LegalPage>
  );
}
