import { useEffect, useId, useMemo, useState } from "react";
import { useMutation, useQuery } from "@connectrpc/connect-query";
import { useQueryClient } from "@tanstack/react-query";
import { BookOpen, FilePlus2, Link2 } from "lucide-react";

import { CampaignService, NodeType, VoiceService } from "@gen/glyphoxa/management/v1/management_pb";
import type { Character, Node } from "@gen/glyphoxa/management/v1/management_pb";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog";
import { Dialog } from "@/components/ui/Dialog";
import { ErrorState } from "@/components/ui/ErrorState";
import { Skeleton } from "@/components/ui/Skeleton";
import { Switch } from "@/components/ui/Switch";
import { Textarea } from "@/components/ui/Textarea";
import { useI18n, type MessageKey, type TFunc } from "@/i18n";
import { errorMessage, errorReason } from "@/lib/connectError";
import { invalidateMethodQueries } from "@/lib/queryClient";
import { useCampaignScreen } from "./campaignContext";
import { MAX_PROFILE_CHARS } from "./MyCharacterPanel";
import { VoiceField } from "./VoiceField";

// The Players view's "Stand-in" fieldset (ADR-0066): what has to be in place
// before the GM can switch a Stand-in on for an absent player's Character.
//
//   voice    the GM's to pick;
//   consent  the PLAYER's. The GM may give it only for a player who has no
//            account (and may always withdraw it); for anyone else the switch
//            is read-only and says where the player decides;
//   profile  the text of the Character's wiki entry. Again the player's: the
//            GM writes it only for a player without an account, and otherwise
//            may only clear it;
//   entry    the wiki entry that holds the profile. A Character whose name was
//            already taken by an entry is left unlinked until the GM links or
//            creates one.
//
// The server enforces every one of these (rails live in the handlers); this
// keeps the GM from being offered what would be refused. One Save sends ONLY
// what the GM changed: `voice` when another voice was picked, `consent` when
// the GM flipped the switch and it ends up somewhere other than where it was.
// An untouched switch never writes consent — a voice change must not turn a
// player's own consent into the GM's, nor take back what the player just gave.
//
// That is why neither field keeps a COPY of the stored value. The Character is
// re-read while the editor is open (on window focus, after every save), and
// the player can give or withdraw consent in that time; a copy seeded at mount
// would then differ from the stored value without the GM having touched it,
// and Save would write the stale copy over the player's answer. So the
// fieldset holds only the GM's own unsaved choice (a "draft"), shows the
// stored value when there is none, and throws a draft away the moment the
// stored value moves under it.

type Blocker = "noConsent" | "noVoice" | "noEntry" | "entryPrivate";

const BLOCKER_LABEL: Record<Blocker, MessageKey> = {
  noConsent: "players.standinNoConsent",
  noVoice: "players.standinNoVoice",
  noEntry: "players.standinNoEntry",
  entryPrivate: "players.standinEntryPrivate",
};

/** What still stops a Stand-in for this Character, in the order to sort it out. */
function standInBlockers(c: Character): Blocker[] {
  const out: Blocker[] = [];
  if (!c.standinAllowed) out.push("noConsent");
  if (c.standinVoice === "") out.push("noVoice");
  // A linked entry the GM keeps to themselves is one a Stand-in cannot read:
  // the server refuses the activation (entry_readable is its rule).
  if (c.nodeId === "") out.push("noEntry");
  else if (!c.entryReadable) out.push("entryPrivate");
  return out;
}

/** The roster row's chip: ready, or the first thing still missing. */
export function StandInChip({ character }: { character: Character }) {
  const { t } = useI18n();
  const [first] = standInBlockers(character);
  return first ? (
    <Badge variant="neutral" size="sm">
      {t(BLOCKER_LABEL[first])}
    </Badge>
  ) : (
    <Badge variant="success" size="sm">
      {t("players.standinReady")}
    </Badge>
  );
}

/** A refused write, in our words where the server names the reason. */
function refusal(err: unknown, t: TFunc): string {
  switch (errorReason(err)) {
    case "standin_consent_player_owned":
      return t("players.standinErrConsentOwned");
    case "character_profile_player_owned":
      return t("players.standinErrProfileOwned");
    case "character_entry_name_taken":
      return t("players.standinErrEntryNameTaken");
    case "character_node_unlinkable":
      return t("players.standinErrUnlinkable");
    case "character_node_private_text":
      return t("players.standinErrPrivateText");
    default:
      return t("common.couldntSave", { message: errorMessage(err) });
  }
}

export function PlayerStandIn({
  character,
  onDirtyChange,
}: {
  character: Character;
  /** Reports unsaved edits in the fieldset (voice, consent, profile). */
  onDirtyChange?: (dirty: boolean) => void;
}) {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const { campaign, openView } = useCampaignScreen();
  const consentHintId = useId();
  // Soft: a deployment without a TTS key has no catalog, and the field still
  // shows the voice that is stored.
  const voicesQuery = useQuery(VoiceService.method.listVoices, {});

  // null = the GM has not touched it; the stored value shows.
  const [voiceDraft, setVoiceDraft] = useState<string | null>(null);
  const [consentDraft, setConsentDraft] = useState<boolean | null>(null);
  const [profileDirty, setProfileDirty] = useState(false);

  // The stored value moved (the player decided, a save landed, another tab
  // changed it): what is stored now wins over a draft made against the old one.
  const [seenVoice, setSeenVoice] = useState(character.standinVoice);
  if (seenVoice !== character.standinVoice) {
    setSeenVoice(character.standinVoice);
    setVoiceDraft(null);
  }
  const [seenConsent, setSeenConsent] = useState(character.standinConsent);
  if (seenConsent !== character.standinConsent) {
    setSeenConsent(character.standinConsent);
    setConsentDraft(null);
  }
  // Withdrawing is always the GM's to do; giving is theirs only for a player
  // with no account, or for the Character they play themselves (isOwn).
  const consentLocked = character.playerHasAccount && !character.isOwn && !character.standinConsent;
  // The lock can turn on under an unsaved "on" (the player signed in, or the
  // Character was rebound to an account holder). A locked switch cannot be
  // flipped back, and the server refuses the whole save over that consent —
  // the voice with it — so the draft goes.
  if (consentLocked && consentDraft !== null) setConsentDraft(null);
  const voice = voiceDraft ?? character.standinVoice;
  const consent = consentDraft ?? character.standinConsent;

  const save = useMutation(CampaignService.method.setCharacterStandIn, {
    onSuccess: () => void invalidateMethodQueries(queryClient, CampaignService.method.listCharacters),
  });

  // Only a draft can be a change — and one flipped back to the stored value is
  // no edit. The list re-read after a save moves the stored value, which drops
  // the draft and makes the fieldset clean again.
  const voiceChanged = voiceDraft !== null && voiceDraft !== character.standinVoice;
  const consentChanged = consentDraft !== null && consentDraft !== character.standinConsent;
  const dirty = voiceChanged || consentChanged;
  useEffect(() => {
    onDirtyChange?.(dirty || profileDirty);
  }, [dirty, profileDirty, onDirtyChange]);
  useEffect(
    () => () => onDirtyChange?.(false), // unmount lifts the guard
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [],
  );

  const submit = () => {
    if (!dirty || save.isPending) return;
    save.mutate({
      id: character.id,
      ...(voiceChanged ? { voice: voiceDraft } : {}),
      ...(consentChanged ? { consent: consentDraft } : {}),
    });
  };

  const blockers = standInBlockers(character);
  // The player decides — under My character, which exists only for someone the
  // campaign is shared with. Having an account is not that (they may have
  // signed up for a table of their own), and binding a Character shares
  // nothing. So for an account holder who is NOT a guest of this campaign, say
  // where the GM sorts it out.
  const needsSharing = character.playerHasAccount && !character.isOwn && !character.playerIsGuest;

  return (
    <fieldset className="gx-standin">
      <legend className="gx-standin__legend">{t("players.standinTitle")}</legend>
      <p className="gx-field__hint">{t("players.standinLede")}</p>

      <div className="gx-standin__chips">
        {blockers.length === 0 ? (
          <Badge variant="success" size="sm">
            {t("players.standinReady")}
          </Badge>
        ) : (
          blockers.map((b) => (
            <Badge key={b} variant="neutral" size="sm">
              {t(BLOCKER_LABEL[b])}
            </Badge>
          ))
        )}
      </div>

      <VoiceField
        label={t("players.standinVoiceLabel")}
        voicesQuery={voicesQuery}
        value={voice}
        onChange={setVoiceDraft}
        campaignLanguage={campaign?.language}
      />

      <div className="gx-standin__consent">
        <Switch
          label={t("players.standinConsentSwitch")}
          checked={consent}
          disabled={consentLocked}
          aria-describedby={consentHintId}
          onCheckedChange={setConsentDraft}
        />
        <span className="gx-field__hint" id={consentHintId}>
          {character.isOwn
            ? t("players.standinConsentOwn")
            : character.playerHasAccount
              ? t("players.standinConsentPlayerDecides")
              : t("players.standinConsentProxy")}
        </span>
        {character.nodeId !== "" && !character.entryReadable && (
          <span className="gx-standin__warning" role="status">
            {t("players.standinEntryPrivateHint")}
          </span>
        )}
        {needsSharing && (
          <span className="gx-standin__sharing">
            <span className="gx-field__hint">{t("players.standinConsentNeedsSharing")}</span>
            <Button variant="ghost" size="sm" onClick={() => openView("sharing")}>
              {t("players.standinOpenSharing")}
            </Button>
          </span>
        )}
        {character.standinConsent && character.standinConsentBy === "player" && (
          <span className="gx-field__hint">{t("players.standinConsentByPlayer")}</span>
        )}
        {character.standinConsent && character.standinConsentBy === "gm" && (
          <span className="gx-field__hint">{t("players.standinConsentByGm")}</span>
        )}
        {character.standinConsent && !character.standinAllowed && (
          <span className="gx-standin__warning" role="status">
            {t("players.standinConsentStale")}
          </span>
        )}
      </div>

      <div className="gx-standin__actions">
        <Button variant="secondary" size="sm" onClick={submit} disabled={!dirty || save.isPending}>
          {save.isPending ? t("common.saving") : t("players.standinSave")}
        </Button>
        {save.isError && (
          <span className="gx-editor__status gx-editor__status--error" role="alert">
            {refusal(save.error, t)}
          </span>
        )}
      </div>

      <StandInEntry character={character} onProfileDirtyChange={setProfileDirty} />
    </fieldset>
  );
}

// StandInEntry is the Character's wiki entry and the Player Profile it holds.
function StandInEntry({
  character,
  onProfileDirtyChange,
}: {
  character: Character;
  onProfileDirtyChange: (dirty: boolean) => void;
}) {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const { openNode } = useCampaignScreen();
  const nodesQuery = useQuery(CampaignService.method.listNodes, {});
  const [picking, setPicking] = useState(false);
  const [confirmLink, setConfirmLink] = useState<Node | null>(null);

  const setNode = useMutation(CampaignService.method.setCharacterNode, {
    onSuccess: () =>
      void invalidateMethodQueries(
        queryClient,
        CampaignService.method.listCharacters,
        CampaignService.method.listNodes,
      ),
  });

  // What may be linked: a `character` entry no Character holds yet — and no
  // Agent either: an NPC's voiced entry is the NPC's, and linking it would turn
  // the GM's own text into a Player Profile only the player may change. The one
  // that already carries this Character's name is almost always the one meant.
  const candidates = useMemo(() => {
    const same = (n: Node) => n.name.trim().toLowerCase() === character.name.trim().toLowerCase();
    return (nodesQuery.data?.nodes ?? [])
      .filter((n) => n.nodeType === NodeType.CHARACTER && n.characterId === "" && n.agentId === "")
      .sort((a, b) => Number(same(b)) - Number(same(a)) || a.name.localeCompare(b.name));
  }, [nodesQuery.data, character.name]);

  if (character.nodeId !== "") {
    const node = nodesQuery.data?.nodes.find((n) => n.id === character.nodeId);
    return (
      <div className="gx-standin__entry">
        {node ? (
          <StandInProfile
            // Keyed on the entry: linking another one re-seeds the text.
            key={node.id}
            character={character}
            body={node.body}
            onDirtyChange={onProfileDirtyChange}
          />
        ) : // Still reading — the first read, or the re-read a just-created or
        // just-linked entry arrives with. "Couldn't be loaded" is only true of
        // a read that has settled without it.
        nodesQuery.isFetching ? (
          <Skeleton lines={2} />
        ) : (
          <span className="gx-field__hint">{t("players.standinProfileUnavailable")}</span>
        )}
        <div className="gx-standin__actions">
          <Button
            variant="ghost"
            size="sm"
            iconStart={<BookOpen size={14} />}
            onClick={() => openNode(character.nodeId)}
          >
            {t("players.standinOpenEntry")}
          </Button>
        </div>
      </div>
    );
  }

  return (
    <div className="gx-standin__entry">
      <span className="gx-field__label">{t("players.standinProfileLabel")}</span>
      <span className="gx-field__hint">{t("players.standinNoEntryHint")}</span>
      <div className="gx-standin__actions">
        <Button
          variant="secondary"
          size="sm"
          iconStart={<Link2 size={14} />}
          disabled={setNode.isPending}
          onClick={() => setPicking(true)}
        >
          {t("players.standinLinkEntry")}
        </Button>
        <Button
          variant="secondary"
          size="sm"
          iconStart={<FilePlus2 size={14} />}
          disabled={setNode.isPending}
          // No node id: the server creates (or adopts) the entry.
          onClick={() => setNode.mutate({ id: character.id, nodeId: "" })}
        >
          {t("players.standinCreateEntry")}
        </Button>
      </div>
      {setNode.isError && (
        <span className="gx-editor__status gx-editor__status--error" role="alert">
          {refusal(setNode.error, t)}
        </span>
      )}

      <Dialog
        open={picking}
        onOpenChange={setPicking}
        size="sm"
        title={t("players.standinLinkTitle", { name: character.name })}
        description={t("players.standinLinkDesc")}
      >
        {/* "Nothing to link" is only true of a list that was read. */}
        {!nodesQuery.data ? (
          nodesQuery.isPending ? (
            <Skeleton lines={3} />
          ) : (
            <ErrorState
              size="inline"
              message={errorMessage(nodesQuery.error)}
              onRetry={() => void nodesQuery.refetch()}
              retrying={nodesQuery.isFetching}
            />
          )
        ) : candidates.length === 0 ? (
          <p className="gx-field__hint">{t("players.standinLinkNone")}</p>
        ) : (
          <ul className="gx-standin__candidates">
            {candidates.map((n) => {
              // A GM-only entry that already has text cannot be linked: the
              // text would become the player's own page. The server refuses it
              // (character_node_private_text); do not lead the GM into that.
              const secret = n.gmPrivate && n.body !== "";
              return (
                <li key={n.id}>
                  <button
                    type="button"
                    className="gx-standin__candidate"
                    disabled={secret}
                    onClick={() => {
                      // One dialog at a time: the question replaces the list.
                      setPicking(false);
                      setConfirmLink(n);
                    }}
                  >
                    {n.name}
                  </button>
                  {secret && <span className="gx-field__hint">{t("players.standinLinkPrivateText")}</span>}
                </li>
              );
            })}
          </ul>
        )}
      </Dialog>

      {confirmLink && (
        <ConfirmDialog
          open
          onOpenChange={(open) => {
            if (!open) setConfirmLink(null);
          }}
          title={t("players.standinLinkConfirmTitle", { entry: confirmLink.name, name: character.name })}
          description={t("players.standinLinkConfirmDesc")}
          confirmLabel={t("players.standinLinkConfirm")}
          destructive={false}
          onConfirm={() => {
            setNode.mutate({ id: character.id, nodeId: confirmLink.id });
            setConfirmLink(null);
          }}
        />
      )}
    </div>
  );
}

// StandInProfile is the Player Profile as the GM sees it: a text box for a
// player without an account, the player's own words (and a way to clear them)
// for everyone else.
function StandInProfile({
  character,
  body,
  onDirtyChange,
}: {
  character: Character;
  /** The linked entry's text, as stored. */
  body: string;
  onDirtyChange: (dirty: boolean) => void;
}) {
  const { t } = useI18n();
  const queryClient = useQueryClient();
  const [profile, setProfile] = useState(body);
  const [confirmClear, setConfirmClear] = useState(false);
  const save = useMutation(CampaignService.method.setCharacterProfile, {
    onSuccess: () => void invalidateMethodQueries(queryClient, CampaignService.method.listNodes),
  });

  const editable = !character.playerHasAccount || character.isOwn;
  const dirty = editable && profile !== body;
  useEffect(() => {
    onDirtyChange(dirty);
  }, [dirty, onDirtyChange]);
  useEffect(
    () => () => onDirtyChange(false),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [],
  );

  const length = [...profile].length;
  const tooLong = length > MAX_PROFILE_CHARS;
  const error = save.isError && (
    <span className="gx-editor__status gx-editor__status--error" role="alert">
      {refusal(save.error, t)}
    </span>
  );

  if (!editable) {
    return (
      <div className="gx-field">
        <span className="gx-field__label">{t("players.standinProfileLabel")}</span>
        {body.trim() === "" ? (
          <span className="gx-field__hint">{t("players.standinProfileEmpty")}</span>
        ) : (
          <p className="gx-standin__profile">{body}</p>
        )}
        <span className="gx-field__hint">{t("players.standinProfilePlayerOwned")}</span>
        {body.trim() !== "" && (
          <div className="gx-standin__actions">
            <Button variant="ghost" size="sm" disabled={save.isPending} onClick={() => setConfirmClear(true)}>
              {t("players.standinProfileClear")}
            </Button>
            {error}
          </div>
        )}
        {confirmClear && (
          <ConfirmDialog
            open
            onOpenChange={(open) => {
              if (!open) setConfirmClear(false);
            }}
            title={t("players.standinProfileClearTitle", { name: character.name })}
            description={t("players.standinProfileClearDesc")}
            confirmLabel={t("players.standinProfileClear")}
            onConfirm={() => {
              save.mutate({ id: character.id, profile: "" });
              setConfirmClear(false);
            }}
          />
        )}
      </div>
    );
  }

  const count = t("character.profileCount", { n: length, max: MAX_PROFILE_CHARS });
  return (
    <>
      <Textarea
        label={t("players.standinProfileLabel")}
        hint={`${t("players.standinProfileProxyHint")} ${count}`}
        error={tooLong ? `${t("character.profileTooLong", { max: MAX_PROFILE_CHARS })} ${count}` : null}
        autoGrow
        rows={4}
        maxRows={16}
        value={profile}
        onChange={(e) => setProfile(e.target.value)}
      />
      <div className="gx-standin__actions">
        <Button
          variant="secondary"
          size="sm"
          disabled={!dirty || tooLong || save.isPending}
          onClick={() => save.mutate({ id: character.id, profile })}
        >
          {save.isPending ? t("common.saving") : t("players.standinProfileSave")}
        </Button>
        {error}
      </div>
    </>
  );
}
