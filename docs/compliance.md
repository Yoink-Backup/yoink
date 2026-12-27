# Compliance

This page explains which properties of Yoink! can serve as evidence under backup and record-keeping rules, and where
that evidence ends. It is for the people who answer an auditor: it names the controls, not the steps to pass an audit.

## What the platform enforces

Three properties of the platform bear on these rules:

- **Locked.** Yoink! refuses a store whose lock is weaker than compliance mode: the backend itself locks every backup
  from its write until its retention ends, so no key, not even an administrator's, can delete the backup or shorten
  its lock ([hosting contract](hosting-contract.md#object-storage)).
- **Encrypted.** Backups are encrypted before they leave the data's namespace
  ([security model](security-model.md#keys-and-encryption)).
- **Tested.** Scheduled restore tests restore the backups into isolated targets, verify them and leave a dated
  record ([security model](security-model.md#restore-targets)).

## What the evidence covers

The locks, the encryption and the records can serve as evidence for protected, isolated and tested backups under
ISO/IEC 27001:2022 Annex A 8.13, SOC 2, BSI C5:2020, NIS2 Art. 21(2)(c), DORA Art. 12, CIS Controls v8 11.3 and 11.4,
and NIST CSF 2.0 PR.DS-11.

[`yoink report`](reference/report.md) states per data set, with the evidence and a date, whether these properties held
when it ran. It is not stored or scheduled by the platform.

## Where the evidence ends

Some rules ask for records that cannot be altered or erased: SEC Rule 17a-4(f) (its non-rewriteable, non-erasable
option) with FINRA Rule 4511, and MiFID II's Delegated Regulation (EU) 2017/565 Art. 72(1). For these rules, a regulated
user also needs the storage backend's own assessment against the rule.
