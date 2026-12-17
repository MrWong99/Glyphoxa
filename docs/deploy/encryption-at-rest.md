# Encryption at rest

**Required** for every deployment that holds other people's data. Glyphoxa
stores recorded voices, transcripts and Discord account data, and Discord's
Developer Terms (section 5c) demand encryption at rest for the latter. The
reasoning is in [ADR-0073](../adr/0073-encryption-at-rest.md).

| Data | Encrypted by | You have to |
|---|---|---|
| Provider keys, bot tokens | Glyphoxa (`GLYPHOXA_SECRET`) | nothing |
| Highlight clips, generated and uploaded images | Glyphoxa (key derived from `GLYPHOXA_SECRET`) | nothing |
| Nightly dumps | the backup job, to your public key | [create a key pair](#backups) |
| Transcripts, accounts, activity, everything else in Postgres | the disk | [encrypt the disk](#the-disk) |

## The disk

### Cloud servers

Check what the provider really encrypts. Managed Postgres and the block storage
of the large providers are usually encrypted by default. Plain VPS disks are
usually **not**: put the k3s data directory (`/var/lib/rancher/k3s`) and the
backup directory on a LUKS volume there.

### Proxmox: the whole VM disk, unlocked by the host's TPM

LUKS on the host, below the VM, covers the database, its WAL, the dumps, the
cluster Secrets and the logs in one step, and nothing changes inside the VM.

This protects a disk that is removed, sold or thrown away. It does **not**
protect against someone who takes the whole machine, because the TPM unlocks it
at boot. If you need that, skip the `systemd-cryptenroll` step and leave
`/etc/crypttab` and the `pve-guests` drop-in alone. After every host reboot, run
`cryptsetup open /dev/pve/glyphoxa-luks glyphoxa && qm start 101`. The site stays
down until you do.

You need a TPM 2.0 (`cat /sys/class/tpm/tpm0/tpm_version_major` prints `2`) and
free space for a second copy of the disk. The example uses VM `101` with a 64 GiB
disk on the default `pve/data` thin pool. Run it on the Proxmox host.

```sh
apt install cryptsetup systemd-cryptsetup tpm2-tools

# The LUKS header takes 16 MiB, so the volume is slightly larger than the disk.
lvcreate -V 65600M -T pve/data -n glyphoxa-luks

# 1. A recovery passphrase. Create it on ANOTHER machine, store it in your
#    password manager, and paste it here. It is the only way in if the TPM or
#    the mainboard dies.
cryptsetup luksFormat --type luks2 /dev/pve/glyphoxa-luks

# 2. Let this machine's TPM open it.
systemd-cryptenroll --tpm2-device=auto --tpm2-pcrs=7 /dev/pve/glyphoxa-luks

# 3. Open it at boot, and start guests only afterwards. `nofail` and `headless`
#    keep the host reachable over SSH when the unlock fails.
echo 'glyphoxa /dev/pve/glyphoxa-luks none luks,tpm2-device=auto,discard,nofail,headless=1' >> /etc/crypttab
mkdir -p /etc/systemd/system/pve-guests.service.d
cat > /etc/systemd/system/pve-guests.service.d/luks.conf <<'EOF'
[Unit]
Wants=systemd-cryptsetup@glyphoxa.service
After=systemd-cryptsetup@glyphoxa.service
EOF
systemctl daemon-reload
systemctl start systemd-cryptsetup@glyphoxa.service

# 4. Copy the stopped VM's disk and point the VM at the copy. Each step runs
#    only if the one before it succeeded.
qm shutdown 101 &&
  dd if=/dev/pve/vm-101-disk-0 of=/dev/mapper/glyphoxa bs=4M conv=fsync status=progress &&
  cmp -n "$(blockdev --getsize64 /dev/pve/vm-101-disk-0)" /dev/pve/vm-101-disk-0 /dev/mapper/glyphoxa &&
  qm set 101 --scsi0 /dev/mapper/glyphoxa,iothread=1,discard=on &&
  qm start 101
```

`qm set` keeps the old disk as `unused0`, so the way back is to attach it again.

A VM that uses cloud-init may come up with **new SSH host keys**: Proxmox
regenerates the cloud-init drive when a disk changes, and cloud-init can take
that for a new machine. Compare the new fingerprint through the host before you
trust it: `qm guest exec 101 -- ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`.

Two traps when the encrypted volume is one Proxmox created itself (a
`vm-<id>-disk-<n>` LV encrypted in place, rather than a new LV):

- Proxmox creates VM disks with **autoactivation off**, so the LV is missing at
  boot, the unlock times out after 90 seconds and the VM does not start. Turn it
  on: `lvchange --setautoactivation y pve/vm-100-disk-1`, and check with
  `lvs -o lv_name,lv_autoactivation pve`.
- `cryptsetup reencrypt --encrypt` (2.7) refuses a whole disk that carries a
  partition table ("contains broken LUKS metadata"), with or without a detached
  header. Copying to a new LUKS volume avoids this and keeps the old disk as the
  way back; prefer it whenever the pool has room.

Reboot the host once at the end. Only that proves every volume unlocks and every
VM starts without anyone at the keyboard.
If the TPM ever fails to open the volume, the host still boots and you unlock it
with the recovery passphrase: `cryptsetup open /dev/pve/glyphoxa-luks glyphoxa`,
then `qm start 101`.

**Test a host reboot** before you rely on it: the VM must come back with nobody
typing anything. Then finish the job:

```sh
cryptsetup luksDump /dev/pve/glyphoxa-luks | grep -A1 Tokens   # systemd-tpm2

# Discard the PLAINTEXT disk, then delete it. Check the name twice. Deleting
# alone only returns the blocks to the pool with the data still in them. The
# discard needs `Discards: passdown` on the pool (`lvs -o+discards pve/data`,
# the default), and the disk must read as zeros afterwards.
blkdiscard -f /dev/pve/vm-101-disk-0
cmp -n "$(blockdev --getsize64 /dev/pve/vm-101-disk-0)" /dev/pve/vm-101-disk-0 /dev/zero
qm set 101 --delete unused0
```

On a thin pool, do not overwrite the old disk with zeros instead: that allocates
its full size and can fill the pool.

An SSD can keep stale copies in its spare area that no overwrite reaches. Only a
secure erase of the whole drive removes those, so do that before you sell or
discard it.

Also delete VM snapshots and `vzdump` archives from before the migration. They
contain the plaintext disk. New `vzdump` archives contain the **decrypted** disk
too: encrypt them (Proxmox Backup Server can) or keep them on an encrypted
volume.

If the host swaps, encrypt that as well, since guest memory can end up there.
`cryptswap /dev/pve/swap /dev/urandom swap,cipher=aes-xts-plain64,size=512,discard,nofail`
in `/etc/crypttab` and `/dev/mapper/cryptswap none swap sw,nofail 0 0` in
`/etc/fstab` give it a new key every boot. Run `swapoff` and
`blkdiscard -f /dev/pve/swap` first, so nothing old is left underneath.

## Backups

Dumps are encrypted with [age](https://age-encryption.org) (1.3 or newer) to a
public key. Create the pair on a machine that is **not** the server:

```sh
age-keygen -pq -o glyphoxa-backup.key
```

The printed `age1pq1…` key goes into `backup.encryption.recipient` (chart) or
`GX_BACKUP_RECIPIENT` (`deploy/saas/install.sh`). Store the key file in your
password manager. Without it no dump can be opened, by anyone. For a second way
in, create a second pair and give both public keys, separated by a comma.

Update Glyphoxa to v0.26.0 or newer **first**: the backup job uses a command that
older images do not have.

Restoring is in [backup-restore.md](backup-restore.md#restore).

### Coming from an unencrypted backup

The job writes `*.dump.age` from its next run. Plaintext `*.dump` files on the
backup volume age out with the retention period. **The off-site bucket is never
pruned by the job**: delete the old `*.dump` objects there yourself. To keep the history but not the plaintext:

```sh
for f in glyphoxa-*.dump; do
  age -r "$RECIPIENT" -o "$f.age" "$f" && touch -r "$f" "$f.age" && rm "$f"
done
```

`install.sh` writes its CronJob once, and `update.sh` does not touch it. Re-run
`install.sh` with `GX_BACKUP_RECIPIENT` set to replace it.

## Clips and images

Nothing to do: with `GLYPHOXA_SECRET` set, new blobs are encrypted and the web
tier encrypts the existing ones in the background at its next start, then checks
again every 15 minutes (log line `blob encryption sweep complete`). The old plaintext stays in freed database pages
until Postgres reuses them. To clear it now (locks the table briefly):

```sh
psql "$GLYPHOXA_DATABASE_URL" -c 'VACUUM FULL blob;' -c 'CHECKPOINT;'
```

In split mode (separate web and voice pods) pods of the old version cannot read
blobs the new one already encrypted, so clips may fail to play until the rollout
is complete.

## Rotating and losing keys

| Key | Rotate | If lost |
|---|---|---|
| Disk, TPM slot | `systemd-cryptenroll --wipe-slot=tpm2 --tpm2-device=auto --tpm2-pcrs=7 <volume>` | Unlock with the recovery passphrase, then enroll again. Expected after a mainboard swap or a change to the Secure Boot setting. |
| Disk, recovery passphrase | `cryptsetup luksChangeKey <volume>` | Add a new one while the volume still opens: `systemd-cryptenroll --unlock-tpm2-device=auto --password <volume>`. With the TPM gone as well, the disk is lost: restore from a dump. |
| Backup key pair | Create a new pair and set the new public key. Keep the old private key until its last dump has expired. | Old dumps are lost. Set a new key and take a dump at once. |
| Blob key | Set `GLYPHOXA_BLOB_KEY` to a new key (`openssl rand -base64 32`) and move the old value to `GLYPHOXA_BLOB_KEY_PREVIOUS`. Deploy, wait until every old pod is gone **and then** for a web pod start that logs `blob encryption sweep complete` (restart the web pod to get one), then remove the previous one. | Clips and images cannot be opened. Everything else works. |
| `GLYPHOXA_SECRET` | If no `GLYPHOXA_BLOB_KEY` is set, set one first and complete the blob key rotation above: the blob key is derived from this secret. Saved provider keys must be entered again. | Saved provider keys and, without a `GLYPHOXA_BLOB_KEY`, all clips and images are lost. |

In the chart the blob keys are `blobKey` and `blobKeyPrevious`.
