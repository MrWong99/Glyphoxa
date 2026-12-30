import { LegalPage, OperatorValue, Section } from "./LegalPage";
import { OPERATOR, operatorIn } from "./operator";

// The English translation of the Datenschutzerklärung. PrivacyDe (Privacy.tsx)
// is the authoritative text; a change there has to be made here too. Every
// Section carries the GERMAN section's id, so a shared link (#speicherdauer)
// opens the same section in both languages — translations.test.tsx pins that
// the two documents have the same sections in the same order.

export function PrivacyEn() {
  const operator = operatorIn("en", OPERATOR);
  return (
    <LegalPage
      doc="privacy"
      title="Privacy Policy"
      lede="How this instance processes personal data — for game masters, players at the table, and visitors."
    >
      <Section heading="1. Controller" id="verantwortlicher">
        <p>
          The controller within the meaning of the GDPR is:
          <br />
          <OperatorValue value={operator.legalName} />, <OperatorValue value={operator.street} />,{" "}
          <OperatorValue value={operator.city} />, <OperatorValue value={operator.country} />, email:{" "}
          <OperatorValue value={operator.email} />.
        </p>
        {operator.dataProtectionOfficer && (
          <p>Data protection officer: {operator.dataProtectionOfficer}</p>
        )}
        <p>
          <strong>Who is responsible for what at the table:</strong> The game master (GM)
          decides which campaign is played, who is invited, which recording features are
          switched on, and when data is deleted. The GM is therefore responsible for the
          content of their campaign; the operator of this instance provides the technical
          platform and in that respect acts on the GM's instructions (processing on behalf
          of a controller, Art. 28 GDPR). If you have questions about the content of a
          campaign, please ask your GM first — you can of course also exercise your data
          protection rights directly with the operator.
        </p>
      </Section>

      <Section heading="2. Signing in with Discord" id="anmeldung-ueber-discord">
        <p>
          You can only sign in through Discord (OAuth 2.0). When you do, we process the
          account details Discord sends us: your Discord user ID, your username or display
          name and, if you have one, the URL of your profile picture. We do not store a
          password.
        </p>
        <p>
          The purpose is to authenticate you and to link your content to your account; the
          legal basis is Art. 6(1)(b) GDPR (performance of the user agreement). Your login
          session is kept with technically necessary cookies: a session cookie, a CSRF
          protection cookie, and a short-lived cookie during sign-in (Art. 6(1)(f) GDPR;
          section 25(2) no. 2 of the German TDDDG — no consent banner is needed because
          there is no tracking). We do not use analytics or advertising cookies.
        </p>
        <p>
          For each login session we store the IP address and the browser identification
          (user agent). We also log every sign-in, including rejected ones, and every action
          that changes something (such as creating, editing or deleting content, invitations
          and sharing, slash commands in Discord), with the time, Discord user ID and display
          name, the campaign concerned, the identifiers of the entries concerned, the
          outcome, and the IP address and user agent. The content itself is not stored in
          this log. The purpose is to prevent abuse and to make changes in shared campaigns
          traceable; the legal basis is Art. 6(1)(f) GDPR.
        </p>
        <p>
          Your use of Discord itself is subject to Discord's own privacy policy (Discord
          Netherlands B.V. / Discord Inc.).
        </p>
      </Section>

      <Section heading="3. Voice sessions: transcription" id="sprachsitzungen-transkription">
        <p>
          <strong>Every voice session is transcribed.</strong> When the bot joins a Discord
          voice channel, it says so once in the channel's text chat. The following is
          processed:
        </p>
        <ul>
          <li>
            the participants' spoken audio — <em>only transiently</em>, for speech
            recognition; it is not stored permanently (exception: the recording feature
            described in section 4, which is based on explicit consent),
          </li>
          <li>
            the resulting <strong>transcript text</strong>, stored per campaign as
            individual lines and as combined passages,
          </li>
          <li>
            <strong>vector embeddings</strong> of these passages, so that the agents can
            remember earlier scenes during the game and the GM can search the transcript,
          </li>
          <li>
            the <strong>Discord user ID of the person speaking</strong>, to attribute the line
            (or the character name assigned to that person),
          </li>
          <li>technical metadata of the session (timestamps, channel, duration).</li>
        </ul>
        <p>
          The purpose is the core function of the service: the agents' replies in the game,
          recaps, and a searchable campaign memory. The legal basis is Art. 6(1)(b) GDPR
          towards the GM and Art. 6(1)(f) GDPR towards the other players (legitimate interest
          in keeping a record of the shared game), who are informed in the text channel before
          the session starts. If you do not want to be transcribed, please do not join the
          voice session and talk to your GM — they can end the session at any time and delete
          the campaign including all transcripts. You can ask the operator to delete
          individual transcript passages (section 8). The planning call with the Butler is
          not a voice session; section 3a applies to it.
        </p>
      </Section>

      <Section heading="3a. Planning call with the Butler" id="3a-planungsanruf-mit-dem-butler">
        <p>
          Outside a voice session, the GM can bring the Butler, the AI assistant of their
          campaign, into a Discord voice channel for a <strong>planning call</strong>, to
          prepare the campaign by talking. A planning call is not a voice session: it
          produces no transcript as described in section 3, no embeddings and no audio
          recording. When it starts, the bot says so once in the channel's text chat and
          states whom it listens to. The following is processed:
        </p>
        <ul>
          <li>
            the spoken audio{" "}
            <strong>only of the people who are allowed to talk to the Butler</strong> —{" "}
            <em>only transiently</em>, for speech recognition; it is not stored. By default
            only the GM is allowed to talk. If the GM opens the call to everyone when
            starting it, this is everyone in the voice channel. The audio of everyone else
            in the channel also reaches this instance for technical reasons, but is
            discarded there immediately: it is not passed to speech recognition, not
            transcribed, not stored and not sent to any provider,
          </li>
          <li>
            the resulting <strong>text</strong>: what the people allowed to talk say in the
            voice channel during the call counts as addressed to the Butler, even if they
            do not call it by name. It is transcribed and stored, together with the
            Butler's answers, in the planning chat conversation from which the GM started
            the call — not in the transcript of a voice session and{" "}
            <strong>without attributing it to the person speaking</strong>: neither a
            Discord user ID nor a name is stored with what was said.
          </li>
        </ul>
        <p>
          The purpose is to prepare the game in conversation with the Butler. For this,
          audio and text are sent to the providers named in section 5 for speech
          recognition, the language model and speech synthesis; everyone in the voice
          channel hears the Butler's answers. The legal basis is Art. 6(1)(b) GDPR towards
          the GM and Art. 6(1)(f) GDPR towards the other people in the channel (legitimate
          interest in preparing the game): in every call for briefly receiving and
          immediately discarding their audio, and in a call opened to everyone also for
          transcription and storage. The people in the channel are informed by the notice
          in the text channel. If you do not want to be
          transcribed, please stay out of the voice channel during a call that is open to
          everyone and talk to your GM — they can end the call at any time.
        </p>
        <p>
          The conversation stays stored until the GM deletes that conversation or the
          campaign (section 7). Because what was said is not attributed to a person, one
          particular person's statements cannot be picked out separately; they are
          therefore erased by the GM or the operator deleting the conversation concerned
          (section 8). If the Butler, when asked during the call, files something as a
          proposal for the campaign knowledge or prepares a scene, that entry is stored
          separately from the conversation and is deleted there by the GM or the operator.
          Planning chat conversations are part of the campaign export the GM
          can create — even if the GM does not include the session history with the
          transcripts in it. However, if a conversation contains what was said in a call
          opened to everyone, it is exported only together with the session history.
        </p>
      </Section>

      <Section
        heading="4. Session Highlights and Session Recordings (audio recording, optional)"
        id="session-highlights-audioaufnahme-freiwillig"
      >
        <p>
          A GM can optionally switch on “Session Highlights” or start a full{" "}
          <strong>session recording</strong> during a voice session. Only then is any audio
          buffered or recorded at all, as follows:
        </p>
        <ul>
          <li>
            The bot posts a consent request in the text channel with the buttons
            <strong> Consent</strong> and <strong>Revoke</strong>.
          </li>
          <li>
            Only the audio of people who have pressed <strong>Consent</strong> enters the
            volatile ring buffer (about 120 seconds for highlights) or an active session
            recording (Art. 6(1)(a) GDPR). Without your consent, your audio is never
            buffered or recorded. You can withdraw your consent at any time with effect for
            the future; from the moment of withdrawal, your audio is no longer recorded.
          </li>
          <li>
            The ring buffer for highlights is discarded completely at the end of the voice
            session.
          </li>
          <li>
            Candidate clips cut from it are kept until the GM has reviewed them and are
            deleted automatically after 7 days at the latest.
          </li>
          <li>
            Only highlights the GM has explicitly kept are stored permanently, until they are
            deleted.
          </li>
          <li>
            <strong>Session recordings:</strong> When the GM starts a session recording,
            the audio of consenting participants and the agents is mixed into a single audio
            file (Ogg/Opus) and stored in encrypted chunks; any active recording stops
            automatically when the voice session ends. Only the GM can play, download or
            delete session recordings; they are excluded from campaign exports and are
            deleted automatically once the configured retention period expires (default: 7
            days, section 7). Nothing leaves this instance without an explicit action by the
            GM.
          </li>
        </ul>
        <p>The voices of agents/NPCs are synthetic and contain no personal data of the participants.</p>
      </Section>

      <Section
        heading="4a. Player profile, session journal and AI stand-in"
        id="4a-spielerprofil-sitzungsjournal-und-ki-vertretung"
      >
        <p>
          If a Discord account is linked to a player character in a campaign, three more
          features apply:
        </p>
        <ul>
          <li>
            <strong>Player profile:</strong> You can write a short text about your own
            character. It is visible to everyone who may read the campaign wiki and is stored
            until you change it or the campaign is deleted. The campaign's agents do not
            receive it — only your own AI stand-in (below) does, if you have agreed to one.
          </li>
          <li>
            <strong>Session journal:</strong> After every voice session in which you spoke,
            your transcript lines from that session are sent to one of the language model
            providers named in section 5, which writes a short, non-canonical note about your
            character from them (where they were, what they wanted, what they last did). Only
            you and the GM can see the note; you can delete your own entries at any time. Up to
            two lasting facts from it are put to the GM as suggestions and only become campaign
            knowledge if the GM approves. As with transcription, the legal basis is
            Art. 6(1)(f) GDPR (legitimate interest in continuing the shared game); you can
            object at any time (section 8).
          </li>
          <li>
            <strong>AI stand-in:</strong> If you miss a session, the GM can have an AI voice
            speak for your character for that one session — <em>only with your consent</em>{" "}
            (Art. 6(1)(a) GDPR), which you give under “My character” and can withdraw at any
            time with effect for the future. If a person has no Glyphoxa account, the GM
            records their answer for them; as soon as the person has an account, only their own
            consent counts. The stand-in uses your profile, your character's wiki entry and
            your session journal, and speaks with a synthetic voice, never with your own. Every
            time it is switched on, a notice appears in the text channel; what it says is
            marked in the transcript as the stand-in and never treated as something you said.
            The consent is not carried over when a campaign is exported.
          </li>
        </ul>
      </Section>

      <Section
        heading="5. Recipients and service providers"
        id="empfaenger-und-eingesetzte-dienstleister"
      >
        <p>
          To provide the service, content is sent to the following providers. Which of them are
          actually used depends on how your campaign is configured (every GM can add their own
          access keys — the contract is then between them and the provider concerned):
        </p>
        <ul>
          <li>
            <strong>Discord</strong> — voice and text channels, sign-in. The service cannot be
            used without Discord.
          </li>
          <li>
            <strong>ElevenLabs</strong> (USA) — speech recognition and speech synthesis:
            receives audio excerpts or the text to be spoken.
          </li>
          <li>
            <strong>Groq</strong> and other language model providers (<strong>Anthropic</strong>{" "}
            (USA), Google Gemini, OpenAI-compatible endpoints) — receive the conversation
            context (transcript text, campaign notes) in order to generate replies.
          </li>
          <li>
            <strong>Google Gemini</strong> — image generation for campaign illustrations:
            receives the image description.
          </li>
          <li>
            <strong>The Butler's web search</strong> — if the GM explicitly asks the Butler
            during a voice session to look something up on the internet, the search query (a few
            keywords, which may be derived from what was said) is sent, depending on the
            deployment configuration, to <strong>Google Gemini</strong> (USA, Grounding with
            Google Search) or <strong>Anthropic</strong> (USA), which runs the search through
            its search service and returns a short answer. This also applies if a different
            language model is configured for the campaign. Without such a request there is no
            web search, and only the search query is sent, not the transcript of the session.
            The GM can switch this feature off for each campaign.
          </li>
          {operator.edgeProvider && (
            <li>
              <strong>{operator.edgeProvider}</strong> — reverse proxy and TLS termination for
              web access. All web traffic of this instance passes through this provider, which
              produces connection data (including IP address, requested address, time and
              browser identification). Because transport encryption ends there, the provider can
              process the contents of the web interface in plain text. The <em>live</em> audio
              of a voice session does not take this route: it flows directly between this
              instance, Discord and the speech providers named in this section. Stored highlight
              clips and session recordings (section 4), however, are delivered through this
              provider like any other web content when the GM plays or downloads them in the
              web interface.
            </li>
          )}
        </ul>
        <p>
          Where providers are based in the USA, data is transferred on the basis of standard
          contractual clauses or, where the provider is certified, the EU-US Data Privacy
          Framework (Art. 45/46 GDPR). Despite these safeguards, a level of data protection
          equivalent to European standards cannot be guaranteed in every case; in particular,
          access by authorities there cannot be ruled out.
        </p>
      </Section>

      <Section heading="6. Where data is stored" id="speicherort">
        <p>
          The database of this instance — accounts, campaigns, transcripts, embeddings,
          stored highlights and session recordings — is located at:{" "}
          <OperatorValue value={operator.hostingLocation} />. Data is only sent to the
          providers named in section 5 to provide the function concerned.
        </p>
        <p>
          Highlight clips, session recordings, stored images and access keys for external
          providers are encrypted by the application before they are stored.{" "}
          {operator.encryptedStorage && (
            <>
              In addition, the disk that holds the database is encrypted. Backups of the
              database are only stored in encrypted form; the key to open them is not on the
              server.{" "}
            </>
          )}
          For the
          application to work, the server processes the data in plain text while it is
          running; this is not end-to-end encryption.
        </p>
      </Section>

      <Section heading="7. How long data is stored" id="speicherdauer">
        <ul>
          <li>
            <strong>Account and campaign data:</strong> campaigns until the GM deletes them.
            GMs can immediately and permanently erase their entire table (Tenant) — including
            all campaigns, transcripts, highlights, encrypted media blobs, provider keys,
            active login sessions, and (when no other table is bound) their user account — at
            any time under “Setup → Name and removal”; any live voice session or planning
            call is stopped automatically. Alternatively, you can ask the operator to delete
            your account at any time (section 8). Activity log entries (section 2) are stored
            separately without foreign keys and are purged automatically after their retention
            period; encrypted database backups expire through the normal backup rotation.
          </li>
          <li>
            <strong>Transcripts and embeddings:</strong> until the GM deletes the campaign —
            deleting a campaign removes its transcripts, embeddings and highlights completely.
          </li>
          <li>
            <strong>Planning chat conversations (section 3a):</strong> until the GM deletes
            the conversation or the campaign — this includes what was said in a planning
            call.
          </li>
          <li>
            <strong>Player profiles and session journal:</strong> until you or the GM delete
            them or the campaign is deleted.
          </li>
          <li>
            <strong>Audio ring buffer:</strong> about 120 seconds at most, discarded at the end
            of the session at the latest.
          </li>
          <li>
            <strong>Candidate clips:</strong> until reviewed, 7 days at most.
          </li>
          <li>
            <strong>Session recordings (section 4):</strong> until deleted manually by the
            GM (or until the campaign is deleted), and at most until the configured
            retention period expires (default: 7 days after the recording ends), after
            which they are deleted automatically.
          </li>
          <li>
            <strong>Login sessions:</strong> until you log out or they expire (30 days), then
            for one more day at most.
          </li>
          <li>
            <strong>Activity log (section 2):</strong> 180 days.
          </li>
          <li>
            <strong>Server log files:</strong> for a short time, for troubleshooting and to
            prevent abuse (Art. 6(1)(f) GDPR).
          </li>
        </ul>
      </Section>

      <Section heading="8. Your rights" id="ihre-rechte">
        <p>
          You have the right of access (Art. 15), rectification (Art. 16), erasure (Art. 17),
          restriction of processing (Art. 18) and data portability (Art. 20), and the{" "}
          <strong>right to object</strong> to processing based on legitimate interests (Art. 21
          GDPR). You can withdraw any consent you have given — for example for the recording
          feature or the AI stand-in — at any time with effect for the future (Art. 7(3) GDPR),
          in the game with the <strong>Revoke</strong> button or under “My character”.
        </p>
        <p>
          GMs can exercise their right to erasure (Art. 17 GDPR) for their table and account
          directly in the web interface under “Setup → Name and removal”; for all other
          requests — or if you want the operator to erase a table or account for you — contact{" "}
          <OperatorValue value={operator.email} />. What was said in a planning call (section
          3a) is stored without attributing it to a person; it is erased by the GM or the
          operator deleting the conversation concerned and any proposals or entries created
          from it. Independently of this, you have the right to lodge a complaint with a
          supervisory authority (Art. 77 GDPR). The competent authority is:{" "}
          <OperatorValue value={operator.supervisoryAuthority} />.
        </p>
      </Section>

      <Section heading="9. Changes to this policy" id="aenderungen-dieser-erklaerung">
        <p>
          This instance is in open beta. We update this policy when the features or the
          providers we use change. The version published here applies.
        </p>
      </Section>
    </LegalPage>
  );
}
