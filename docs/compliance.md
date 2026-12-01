# Compliance

## Overview

Yoink! refuses any store weaker than a compliance-mode lock: every backup is locked from its write until its retention
ends, by the backend itself, so no key, not even an administrator's, can delete it or shorten its lock
([hosting contract](hosting-contract.md#object-storage)). Backups are encrypted before they leave the data's namespace,
and scheduled restore tests prove them in isolated targets and leave a dated record.

That can serve as evidence for protected, isolated and tested backups under ISO/IEC 27001:2022 Annex A 8.13, SOC 2,
BSI C5:2020, NIS2 Art. 21(2)(c), DORA Art. 12, CIS Controls v8 11.3 and 11.4, and NIST CSF 2.0 PR.DS-11.

Some rules ask for records that cannot be altered or erased: SEC Rule 17a-4(f) (its non-rewriteable, non-erasable
option) with FINRA Rule 4511, and MiFID II's Delegated Regulation (EU) 2017/565 Art. 72(1). For these, a regulated user
also needs the storage backend's own assessment against the rule.

!!! note
    This page is not legal advice. Whether a deployment meets a rule is for you and your auditors to decide.
