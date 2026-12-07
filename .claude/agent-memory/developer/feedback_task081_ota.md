---
name: feedback-task081-ota
description: lessons from building the OTA provisioning prototype (task 081) - per-task push override, and designing protocol extensions from static-analysis notes with explicit assumptions
metadata:
  type: feedback
---

For task 081 (iwfcam-bridge OTA provisioning prototype) the task explicitly overrode the usual
iwfcam "direct to main" convention (see [[iwfcam-bridge-direct-main]] in the shared team memory):
commit locally on a `task/<id>` branch, do NOT push, let the team lead decide with the user
afterwards. **Always re-check the task.md for a per-task push/branch override before assuming the
project-wide convention applies** - the two can legitimately disagree, especially for
higher-risk/unverified features like firmware flashing.

When a protocol field layout is only partially documented by upstream static-analysis notes (here:
"payload ~0xcc bytes, URL field up to ~0x98 bytes", no exact byte split), it worked well to:
1. implement a concrete, self-consistent layout anyway (URL field at offset 0, trailing bytes
   zero-filled/reserved),
2. document the assumption explicitly and separately from the confirmed facts, in both the code's
   doc comment and docs/ota.md, and
3. name the specific risk if the assumption is wrong (here: the trailing bytes might need
   id/UPKType/CurrVer if the real controller's queryUpgrade-driven path is ever required).
This was not pushed back on - treat it as the right way to proceed under this kind of uncertainty
rather than blocking on missing confirmation, as long as it's clearly labelled as an assumption.
