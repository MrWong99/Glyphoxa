import { useI18n } from "@/i18n";

import { LegalPage, OperatorValue, Section } from "./LegalPage";
import { OPERATOR } from "./operator";
import { PrivacyEn } from "./PrivacyEn";

// Datenschutzerklärung (#518). A TEMPLATE drafted from established German
// boilerplate and the system's actual data flows — not legal advice, and not
// lawyer-reviewed (an accepted beta risk, decided 2026-07-22).
//
// The substance mirrors what the software really does, so keep it in step with
// the code: Discord OAuth (ADR-0016), always-on transcription into Transcript
// Lines/Chunks + embeddings (ADR-0011/0040), the Planning Call, which is heard
// selectively and stored without a speaker in a planning thread (ADR-0074),
// the opt-in Rollover Tape (ADR-0051) and GM-controlled Session Recordings
// (ADR-0081), the provider subprocessors (ADR-0004),
// and the GM-as-controller / operator-as-processor framing for table
// participants.

/** The document in the display language; the German text is authoritative. */
export function Privacy() {
  const { lang } = useI18n();
  return lang === "de" ? <PrivacyDe /> : <PrivacyEn />;
}

function PrivacyDe() {
  return (
    <LegalPage
      doc="privacy"
      title="Datenschutzerklärung"
      lede="Wie diese Instanz personenbezogene Daten verarbeitet — für Spielleitungen, Spielende am Tisch und Besucher:innen."
    >
      <Section heading="1. Verantwortlicher">
        <p>
          Verantwortlich für die Verarbeitung im Sinne der DSGVO ist:
          <br />
          <OperatorValue value={OPERATOR.legalName} />, <OperatorValue value={OPERATOR.street} />,{" "}
          <OperatorValue value={OPERATOR.city} />, <OperatorValue value={OPERATOR.country} />,
          E-Mail: <OperatorValue value={OPERATOR.email} />.
        </p>
        {OPERATOR.dataProtectionOfficer && (
          <p>Datenschutzbeauftragte(r): {OPERATOR.dataProtectionOfficer}</p>
        )}
        <p>
          <strong>Rollenverteilung am Spieltisch:</strong> Die Spielleitung (GM) entscheidet,
          welche Kampagne läuft, wer eingeladen wird, welche Aufnahmefunktionen aktiviert
          sind und wann Daten gelöscht werden. Für die Inhalte ihrer Kampagne ist damit
          die Spielleitung verantwortlich; der Betreiber dieser Instanz stellt die
          technische Plattform bereit und handelt insoweit weisungsgebunden
          (Auftragsverarbeitung, Art. 28 DSGVO). Wenden Sie sich bei Fragen zu den Inhalten
          einer Kampagne zuerst an Ihre Spielleitung — Betroffenenrechte können Sie
          selbstverständlich auch direkt beim Betreiber geltend machen.
        </p>
      </Section>

      <Section heading="2. Anmeldung über Discord">
        <p>
          Die Anmeldung erfolgt ausschließlich über Discord (OAuth 2.0). Dabei
          verarbeiten wir die von Discord übermittelten Angaben Ihres Kontos:
          Discord-Benutzer-ID, Benutzername bzw. Anzeigename und — sofern vorhanden —
          die URL Ihres Profilbilds. Ein Passwort speichern wir nicht.
        </p>
        <p>
          Zweck ist die Authentifizierung und die Zuordnung Ihrer Inhalte zu Ihrem Konto;
          Rechtsgrundlage ist Art. 6 Abs. 1 lit. b DSGVO (Durchführung des
          Nutzungsverhältnisses). Die Sitzung wird über technisch notwendige Cookies
          gehalten: ein Sitzungs-Cookie, ein CSRF-Schutz-Cookie sowie ein kurzlebiges
          Cookie während des Anmeldevorgangs (Art. 6 Abs. 1 lit. f DSGVO; § 25 Abs. 2
          Nr. 2 TDDDG — kein Einwilligungsbanner nötig, weil kein Tracking stattfindet).
          Wir setzen keine Analyse- oder Werbe-Cookies ein.
        </p>
        <p>
          Zu jeder Anmeldesitzung speichern wir IP-Adresse und Browserkennung
          (User-Agent). Außerdem protokollieren wir jede Anmeldung — auch abgelehnte —
          und jede ändernde Aktion (etwa Anlegen, Bearbeiten oder Löschen von Inhalten,
          Einladungen und Freigaben, Slash-Befehle in Discord) mit Zeitpunkt,
          Discord-Benutzer-ID und Anzeigename, der betroffenen Kampagne, den Kennungen
          der betroffenen Einträge, dem Ergebnis sowie IP-Adresse und User-Agent. Die
          Inhalte selbst werden dabei nicht gespeichert. Zweck ist die Abwehr von
          Missbrauch und die Nachvollziehbarkeit von Änderungen in gemeinsam genutzten
          Kampagnen; Rechtsgrundlage ist Art. 6 Abs. 1 lit. f DSGVO.
        </p>
        <p>
          Der Aufruf von Discord selbst unterliegt der Datenschutzerklärung von Discord
          (Discord Netherlands B.V. / Discord Inc.).
        </p>
      </Section>

      <Section heading="3. Sprachsitzungen: Transkription">
        <p>
          <strong>Jede Voice Session wird transkribiert.</strong> Wenn der Bot einem
          Discord-Sprachkanal beitritt, weist er im zugehörigen Textkanal einmalig darauf
          hin. Verarbeitet werden dabei:
        </p>
        <ul>
          <li>
            das gesprochene Audio der Teilnehmenden — <em>ausschließlich transient</em>, zur
            Spracherkennung; es wird nicht dauerhaft gespeichert (Ausnahme: die unter
            Ziffer 4 beschriebene, ausdrücklich einwilligungsbasierte Aufnahmefunktion),
          </li>
          <li>
            der daraus erzeugte <strong>Transkripttext</strong>, gespeichert je Kampagne als
            einzelne Zeilen und als zusammengefasste Abschnitte,
          </li>
          <li>
            <strong>Vektor-Einbettungen (Embeddings)</strong> dieser Abschnitte, damit die
            Agenten sich im Spielverlauf an frühere Szenen erinnern und die Spielleitung
            das Transkript durchsuchen kann,
          </li>
          <li>
            die <strong>Discord-Benutzer-ID der sprechenden Person</strong> zur Zuordnung der
            Zeile (bzw. der zugeordnete Charaktername),
          </li>
          <li>technische Metadaten der Sitzung (Zeitstempel, Kanal, Dauer).</li>
        </ul>
        <p>
          Zweck ist die Kernfunktion des Dienstes: Antworten der Agenten im Spiel,
          Zusammenfassungen und ein durchsuchbares Kampagnengedächtnis. Rechtsgrundlage
          ist Art. 6 Abs. 1 lit. b DSGVO gegenüber der Spielleitung und Art. 6 Abs. 1
          lit. f DSGVO gegenüber den Mitspielenden (berechtigtes Interesse an der
          Protokollierung des gemeinsamen Spiels), über die vor Sitzungsbeginn im
          Textkanal informiert wird. Wer nicht transkribiert werden möchte, sollte der
          Sprachsitzung nicht beitreten und die Spielleitung ansprechen — sie kann die
          Sitzung jederzeit beenden und die Kampagne samt aller Transkripte löschen.
          Die Löschung einzelner Transkriptpassagen können Sie beim Betreiber verlangen
          (Ziffer 8). Für den Planungsanruf mit dem Butler, der keine Voice Session
          ist, gilt Ziffer 3a.
        </p>
      </Section>

      <Section heading="3a. Planungsanruf mit dem Butler">
        <p>
          Außerhalb einer Voice Session kann die Spielleitung den Butler, den
          KI-Assistenten ihrer Kampagne, zu einem <strong>Planungsanruf</strong> in einen
          Discord-Sprachkanal holen, um die Kampagne im Gespräch vorzubereiten. Ein
          Planungsanruf ist keine Voice Session: Es entstehen weder ein Transkript nach
          Ziffer 3 noch Einbettungen noch eine Audioaufnahme. Beim Start weist der Bot im
          zugehörigen Textkanal einmalig darauf hin und nennt dabei, wem er zuhört.
          Verarbeitet werden:
        </p>
        <ul>
          <li>
            das gesprochene Audio{" "}
            <strong>nur der Personen, die mit dem Butler sprechen dürfen</strong> —{" "}
            <em>ausschließlich transient</em>, zur Spracherkennung; es wird nicht
            gespeichert. Sprechen darf in der Voreinstellung allein die Spielleitung. Gibt
            sie den Anruf beim Start für alle frei, sind es alle Personen im Sprachkanal.
            Das Audio aller anderen Personen im Kanal erreicht diese Instanz technisch
            bedingt ebenfalls, wird dort aber sofort verworfen: Es wird weder der
            Spracherkennung zugeführt noch transkribiert, gespeichert oder an einen
            Anbieter übermittelt,
          </li>
          <li>
            der daraus erzeugte <strong>Text</strong>: Was die zugelassenen Personen
            während des Anrufs im Sprachkanal sagen, gilt als an den Butler gerichtet,
            auch ohne dass er beim Namen genannt wird. Es wird transkribiert und zusammen
            mit den Antworten des Butlers in der Unterhaltung des Planungs-Chats
            gespeichert, aus der die Spielleitung den Anruf gestartet hat — nicht im
            Transkript einer Voice Session und{" "}
            <strong>ohne Zuordnung zur sprechenden Person</strong>: Zu einer Äußerung wird
            weder eine Discord-Benutzer-ID noch ein Name gespeichert.
          </li>
        </ul>
        <p>
          Zweck ist die Vorbereitung des Spiels im Gespräch mit dem Butler. Audio und Text
          werden dazu an die unter Ziffer 5 genannten Anbieter für Spracherkennung,
          Sprachmodell und Sprachsynthese übermittelt; die Antworten des Butlers hören alle
          im Sprachkanal. Rechtsgrundlage ist Art. 6 Abs. 1 lit. b DSGVO gegenüber der
          Spielleitung und Art. 6 Abs. 1 lit. f DSGVO gegenüber den übrigen Personen im
          Kanal (berechtigtes Interesse an der Vorbereitung des Spiels): in jedem Anruf
          für den kurzzeitigen Empfang und das sofortige Verwerfen ihres Audios, in einem
          für alle freigegebenen Anruf zusätzlich für Transkription und Speicherung. Die
          Personen im Kanal werden durch den Hinweis im Textkanal informiert. Wer nicht transkribiert werden möchte, sollte dem Sprachkanal
          während eines freigegebenen Anrufs fernbleiben und die Spielleitung ansprechen —
          sie kann den Anruf jederzeit beenden.
        </p>
        <p>
          Die Unterhaltung bleibt gespeichert, bis die Spielleitung diese Unterhaltung oder
          die Kampagne löscht (Ziffer 7). Weil die Äußerungen keiner Person zugeordnet
          sind, lassen sich die Äußerungen einer bestimmten Person nicht gesondert
          heraussuchen; eine Löschung erfolgt deshalb, indem die Spielleitung oder der
          Betreiber die betreffende Unterhaltung löscht (Ziffer 8). Hält der Butler auf
          Zuruf etwas als Vorschlag für das Kampagnenwissen fest oder bereitet er eine
          Szene vor, wird dieser Eintrag getrennt von der Unterhaltung gespeichert und ist
          dort von der Spielleitung oder dem Betreiber zu löschen. Die Unterhaltungen des
          Planungs-Chats sind Teil des Kampagnenexports, den die Spielleitung erstellen
          kann — auch dann, wenn sie den Session-Verlauf mit den Transkripten nicht
          mitexportiert. Enthält eine Unterhaltung jedoch Äußerungen aus einem für alle
          freigegebenen Anruf, wird sie nur zusammen mit dem Session-Verlauf exportiert.
        </p>
      </Section>

      <Section
        heading="4. Session Highlights und Sitzungsaufnahmen (Audioaufnahme, freiwillig)"
        id="session-highlights-audioaufnahme-freiwillig"
      >
        <p>
          Optional kann eine Spielleitung in einer Voice Session „Session Highlights“
          aktivieren oder eine vollständige <strong>Sitzungsaufnahme</strong> starten.
          Erst dann wird Audio überhaupt zwischengespeichert oder aufgezeichnet, und zwar
          so:
        </p>
        <ul>
          <li>
            Der Bot postet im Textkanal eine Einwilligungsabfrage mit den Schaltflächen
            <strong> Consent</strong> und <strong>Revoke</strong>.
          </li>
          <li>
            Sowohl in den flüchtigen Ringspeicher (rund 120 Sekunden für Highlights) als
            auch in eine gestartete Sitzungsaufnahme gelangt ausschließlich das Audio
            derjenigen Personen, die zuvor <strong>Consent</strong> gedrückt haben
            (Art. 6 Abs. 1 lit. a DSGVO). Ohne Einwilligung wird Ihr Audio zu keinem
            Zeitpunkt zwischengespeichert oder aufgezeichnet. Die Einwilligung ist
            jederzeit mit Wirkung für die Zukunft widerrufbar; ab dem Widerruf wird Ihr
            Audio nicht weiter aufgezeichnet.
          </li>
          <li>
            Der Ringspeicher für Highlights wird am Ende der Sprachsitzung vollständig
            verworfen.
          </li>
          <li>
            Daraus geschnittene Clip-Kandidaten werden bis zur Durchsicht durch die
            Spielleitung aufbewahrt und spätestens nach 7 Tagen automatisch gelöscht.
          </li>
          <li>
            Nur von der Spielleitung ausdrücklich übernommene Highlights bleiben dauerhaft
            gespeichert, bis sie gelöscht werden.
          </li>
          <li>
            <strong>Sitzungsaufnahmen:</strong> Startet die Spielleitung eine
            Sitzungsaufnahme, werden die Audiospuren der einwilligenden Teilnehmenden und
            der Agenten in einer gemeinsamen Audiodatei (Ogg/Opus) in verschlüsselten
            Abschnitten gespeichert; am Ende der Sprachsitzung wird eine laufende Aufnahme
            automatisch beendet. Nur die Spielleitung kann Sitzungsaufnahmen anhören,
            herunterladen oder löschen; sie werden nicht in Kampagnenexporte aufgenommen
            und nach Ablauf der konfigurierten Aufbewahrungsfrist (Standard: 7 Tage,
            Ziffer 7) automatisch gelöscht. Nichts verlässt diese Instanz ohne eine
            ausdrückliche Aktion der Spielleitung.
          </li>
        </ul>
        <p>Die Stimme von Agenten/NPCs ist synthetisch und enthält keine personenbezogenen Daten der Teilnehmenden.</p>
      </Section>

      <Section heading="4a. Spielerprofil, Sitzungsjournal und KI-Vertretung">
        <p>
          Ist ein Discord-Konto in einer Kampagne einem Spielercharakter zugeordnet, kommen
          drei Funktionen hinzu:
        </p>
        <ul>
          <li>
            <strong>Spielerprofil:</strong> Sie können zu Ihrem eigenen Charakter einen
            kurzen Text schreiben. Er ist für alle sichtbar, die das Kampagnenwiki lesen
            dürfen, und wird gespeichert, bis Sie ihn ändern oder die Kampagne gelöscht
            wird. Die Agenten der Kampagne erhalten ihn nicht — nur Ihre eigene
            KI-Vertretung (unten), wenn Sie ihr zugestimmt haben.
          </li>
          <li>
            <strong>Sitzungsjournal:</strong> Nach jeder Sprachsitzung, in der Sie
            gesprochen haben, werden Ihre Transkriptzeilen dieser Sitzung an einen der
            unter Ziffer 5 genannten Sprachmodell-Anbieter übermittelt, der daraus eine
            kurze, nicht kanonische Notiz zu Ihrem Charakter schreibt (wo er war, was er
            wollte, was er zuletzt tat). Die Notiz sehen nur Sie und die Spielleitung; Sie
            können Ihre eigenen Einträge jederzeit löschen. Bis zu zwei dauerhafte
            Fakten daraus werden der Spielleitung als Vorschlag vorgelegt und nur mit
            ihrer Zustimmung ins Kampagnenwissen übernommen. Rechtsgrundlage ist wie bei
            der Transkription Art. 6 Abs. 1 lit. f DSGVO (berechtigtes Interesse an der
            Fortführung des gemeinsamen Spiels); Sie können dem jederzeit widersprechen
            (Ziffer 8).
          </li>
          <li>
            <strong>KI-Vertretung (Stand-in):</strong> Fehlen Sie in einer Sitzung, kann
            die Spielleitung für diese eine Sitzung eine KI-Stimme für Ihren Charakter
            sprechen lassen — <em>nur mit Ihrer Einwilligung</em> (Art. 6 Abs. 1 lit. a
            DSGVO), die Sie unter „Mein Charakter“ erteilen und jederzeit mit Wirkung für
            die Zukunft widerrufen können. Hat eine Person kein Glyphoxa-Konto, hält die
            Spielleitung deren Antwort für sie fest; sobald die Person ein Konto hat, zählt
            nur noch ihre eigene Einwilligung. Die Vertretung nutzt Ihr Profil, den
            Wiki-Eintrag Ihres Charakters und Ihr Sitzungsjournal und spricht mit einer
            synthetischen Stimme, nie mit Ihrer eigenen. Bei jedem Einschalten erscheint
            ein Hinweis im Textkanal; was sie sagt, wird im Transkript als Vertretung
            gekennzeichnet und nie als Ihre eigene Äußerung gewertet. Die Einwilligung
            wird bei einem Kampagnenexport nicht übertragen.
          </li>
        </ul>
      </Section>

      <Section heading="5. Empfänger und eingesetzte Dienstleister">
        <p>
          Zur Erbringung des Dienstes werden Inhalte an die folgenden Anbieter übermittelt.
          Welche davon tatsächlich zum Einsatz kommen, hängt von der Konfiguration Ihrer
          Kampagne ab (jede Spielleitung kann eigene Zugangsschlüssel hinterlegen — dann
          besteht das Vertragsverhältnis zwischen ihr und dem jeweiligen Anbieter):
        </p>
        <ul>
          <li>
            <strong>Discord</strong> — Sprach- und Textkanäle, Anmeldung. Ohne Discord ist
            der Dienst nicht nutzbar.
          </li>
          <li>
            <strong>ElevenLabs</strong> (USA) — Spracherkennung und Sprachsynthese:
            erhält Audioausschnitte bzw. den zu sprechenden Text.
          </li>
          <li>
            <strong>Groq</strong> und weitere Sprachmodell-Anbieter (<strong>Anthropic</strong>{" "}
            (USA), Google Gemini, OpenAI-kompatible Endpunkte) — erhalten den
            Gesprächskontext (Transkripttext, Kampagnennotizen), um Antworten zu erzeugen.
          </li>
          <li>
            <strong>Google Gemini</strong> — Bilderzeugung für Kampagnenillustrationen:
            erhält die jeweilige Bildbeschreibung.
          </li>
          <li>
            <strong>Websuche des Butlers</strong> — bittet die Spielleitung den Butler in
            einer Sprachsitzung ausdrücklich darum, etwas im Internet nachzuschlagen, wird
            die Suchanfrage (wenige Stichworte, die aus dem Gesprochenen abgeleitet sein
            können) je nach Konfiguration an <strong>Google Gemini</strong> (USA, Google
            Search Grounding) oder <strong>Anthropic</strong> (USA) übermittelt, das die
            Suche über seinen Suchdienst ausführt und eine kurze Antwort zurückgibt. Das
            gilt auch dann, wenn für die Kampagne ein anderes Sprachmodell konfiguriert ist.
            Ohne eine solche Bitte findet keine Websuche statt, und übermittelt wird
            dabei allein die Suchanfrage, nicht das Transkript der Sitzung. Die
            Spielleitung kann die Funktion je Kampagne abschalten.
          </li>
          {OPERATOR.edgeProvider && (
            <li>
              <strong>{OPERATOR.edgeProvider}</strong> — Reverse-Proxy und
              TLS-Terminierung für den Web-Zugang. Der gesamte Web-Verkehr dieser
              Instanz wird über diesen Anbieter geleitet; dabei fallen
              Verbindungsdaten an (u. a. IP-Adresse, aufgerufene Adresse,
              Zeitpunkt, Browserkennung). Da die Transportverschlüsselung dort
              endet, kann der Anbieter die Inhalte der Web-Oberfläche im Klartext
              verarbeiten. Das <em>Live</em>-Audio einer Sprachsitzung läuft nicht
              über diesen Weg: es fließt unmittelbar zwischen dieser Instanz,
              Discord und den unter dieser Ziffer genannten Sprach-Anbietern.
              Gespeicherte Highlight-Clips und Sitzungsaufnahmen (Ziffer 4) werden dagegen
              wie jeder andere Web-Inhalt über diesen Anbieter ausgeliefert, sobald die
              Spielleitung sie in der Web-Oberfläche abspielt oder herunterlädt.
            </li>
          )}
        </ul>
        <p>
          Bei Anbietern mit Sitz in den USA erfolgt die Übermittlung auf Grundlage von
          Standardvertragsklauseln bzw. — soweit zertifiziert — des EU-US Data Privacy
          Framework (Art. 45/46 DSGVO). Ein den europäischen Standards entsprechendes
          Datenschutzniveau kann trotz dieser Garantien nicht in jedem Fall zugesichert
          werden; insbesondere sind Zugriffe durch dortige Behörden nicht auszuschließen.
        </p>
      </Section>

      <Section heading="6. Speicherort">
        <p>
          Die Datenbank dieser Instanz — Konten, Kampagnen, Transkripte, Einbettungen,
          gespeicherte Highlights und Sitzungsaufnahmen — liegt an folgendem Ort:{" "}
          <OperatorValue value={OPERATOR.hostingLocation} />. Eine Übermittlung an die
          unter Ziffer 5 genannten Anbieter findet nur zur Erbringung der jeweiligen Funktion
          statt.
        </p>
        <p>
          Highlight-Clips, Sitzungsaufnahmen, gespeicherte Bilder und Zugangsschlüssel für
          externe Anbieter verschlüsselt die Anwendung, bevor sie gespeichert werden.{" "}
          {OPERATOR.encryptedStorage && (
            <>
              Zusätzlich ist der Datenträger, auf dem die Datenbank liegt, verschlüsselt.
              Sicherungskopien der Datenbank werden ausschließlich verschlüsselt
              gespeichert; der Schlüssel zum Öffnen liegt nicht auf dem Server.{" "}
            </>
          )}
          Damit die Anwendung funktioniert, verarbeitet der Server
          die Daten im laufenden Betrieb im Klartext; es handelt sich nicht um eine
          Ende-zu-Ende-Verschlüsselung.
        </p>
      </Section>

      <Section heading="7. Speicherdauer">
        <ul>
          <li>
            <strong>Konto- und Kampagnendaten:</strong> Kampagnen bis zu ihrer Löschung
            durch die Spielleitung. Spielleitungen können ihren gesamten Tisch (Tenant)
            samt aller Kampagnen, Transkripte, Highlights, verschlüsselten Medien-Blobs,
            Anbieter-Schlüssel, aktiven Anmeldesitzungen und — sofern kein weiterer Tisch
            betrieben wird — ihres Benutzerkontos jederzeit selbst unter „Einrichtung →
            Name und Löschen“ sofort und unwiderruflich löschen; laufende Sprachsitzungen
            und Planungsanrufe werden dabei automatisch beendet. Alternativ können Sie die
            Löschung jederzeit beim Betreiber verlangen (Ziffer 8). Einträge im
            Aktivitätsprotokoll (Ziffer 2) sind davon getrennt gespeichert und werden nach
            Ablauf der dort genannten Aufbewahrungsfrist automatisch gelöscht; verschlüsselte
            Datenbanksicherungen laufen im regulären Sicherungszyklus aus.
          </li>
          <li>
            <strong>Transkripte und Einbettungen:</strong> bis die Spielleitung die
            Kampagne löscht — das Löschen einer Kampagne entfernt ihre Transkripte,
            Einbettungen und Highlights vollständig.
          </li>
          <li>
            <strong>Unterhaltungen des Planungs-Chats (Ziffer 3a):</strong> bis die
            Spielleitung die Unterhaltung oder die Kampagne löscht — das gilt auch für
            das, was in einem Planungsanruf gesagt wurde.
          </li>
          <li>
            <strong>Spielerprofile und Sitzungsjournal:</strong> bis Sie bzw. die
            Spielleitung sie löschen oder die Kampagne gelöscht wird.
          </li>
          <li>
            <strong>Audio-Ringspeicher:</strong> maximal ca. 120 Sekunden, Verwerfung
            spätestens am Sitzungsende.
          </li>
          <li>
            <strong>Clip-Kandidaten:</strong> bis zur Durchsicht, spätestens 7 Tage.
          </li>
          <li>
            <strong>Sitzungsaufnahmen (Ziffer 4):</strong> bis zur manuellen Löschung
            durch die Spielleitung (oder Löschung der Kampagne), spätestens jedoch bis
            zum Ablauf der konfigurierten Aufbewahrungsfrist (Standard: 7 Tage nach
            Aufnahmeende), wonach sie automatisch gelöscht werden.
          </li>
          <li>
            <strong>Anmeldesitzungen:</strong> bis zum Abmelden bzw. Ablauf (30 Tage),
            danach höchstens einen weiteren Tag.
          </li>
          <li>
            <strong>Aktivitätsprotokoll (Ziffer 2):</strong> 180 Tage.
          </li>
          <li>
            <strong>Server-Logdateien:</strong> kurzfristig zur Fehlersuche und
            Missbrauchsabwehr (Art. 6 Abs. 1 lit. f DSGVO).
          </li>
        </ul>
      </Section>

      <Section heading="8. Ihre Rechte">
        <p>
          Sie haben das Recht auf Auskunft (Art. 15), Berichtigung (Art. 16), Löschung
          (Art. 17), Einschränkung der Verarbeitung (Art. 18), Datenübertragbarkeit
          (Art. 20) sowie ein <strong>Widerspruchsrecht</strong> gegen Verarbeitungen auf
          Grundlage berechtigter Interessen (Art. 21 DSGVO). Erteilte Einwilligungen —
          etwa für die Aufnahmefunktion oder die KI-Vertretung — können Sie jederzeit mit
          Wirkung für die Zukunft widerrufen (Art. 7 Abs. 3 DSGVO), im Spiel über die
          Schaltfläche <strong> Revoke</strong> bzw. unter „Mein Charakter“.
        </p>
        <p>
          Spielleitungen können ihr Recht auf Löschung (Art. 17 DSGVO) für ihren Tisch und
          ihr Konto unmittelbar in der Web-Oberfläche unter „Einrichtung → Name und Löschen“
          ausüben; für alle übrigen Anfragen — oder wenn der Betreiber einen Tisch oder ein
          Konto für Sie löschen soll — wenden Sie sich an{" "}
          <OperatorValue value={OPERATOR.email} />. Was in einem Planungsanruf gesagt wurde
          (Ziffer 3a), ist keiner Person zugeordnet gespeichert; gelöscht wird es, indem die
          Spielleitung oder der Betreiber die betreffende Unterhaltung sowie etwaige daraus
          entstandene Vorschläge oder Einträge löscht. Unabhängig davon steht Ihnen ein
          Beschwerderecht bei einer Aufsichtsbehörde zu (Art. 77 DSGVO), zuständig ist:{" "}
          <OperatorValue value={OPERATOR.supervisoryAuthority} />.
        </p>
      </Section>

      <Section heading="9. Änderungen dieser Erklärung">
        <p>
          Diese Instanz befindet sich in einer offenen Beta. Wir passen diese Erklärung an,
          wenn sich die Funktionen oder die eingesetzten Anbieter ändern. Es gilt jeweils
          die hier veröffentlichte Fassung.
        </p>
      </Section>
    </LegalPage>
  );
}
