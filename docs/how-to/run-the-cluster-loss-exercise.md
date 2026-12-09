# Run the cluster-loss exercise

This guide shows how to run the PostgreSQL cluster-loss exercise: one Go test that backs up a PostgreSQL database in a
throwaway kind cluster, destroys the cluster and the primary store, and recovers the database from the second store.
Run it to practise or to time a recovery without the platform, alone or with a second operator who performs the
recovery from a kit. The exercise needs no installed Yoink! release, no cloud credentials and no paid services.

## Before you start

- A Linux/amd64 workstation with a checkout of the repository.
- Go, kind, kubectl and Podman. With Docker instead of Podman, set `YOINK_ENGINE=docker` in the command of step 1.
- Network access to pull the pinned public kind and procedure images.

The test uses a fresh kubeconfig, a randomly named kind cluster and two local S3 test servers, so it touches no
cluster of yours.

## Run the exercise

1. In the checkout, run the test:

    ```shell
    YOINK_KIND_LAB=1 YOINK_PROCEDURE_IMAGES=1 YOINK_ENGINE=podman go test -count=1 -timeout=30m -v -run '^TestPostgresClusterLoss$' ./procedures/postgres
    ```

2. Read the last line the test logs. A correct result is `PASS`, after a line with the point's ID and the time from
   the loss to the query that found the recovered rows.

The test:

1. runs the shipped logical capture procedure against a real PostgreSQL pod and seals its point;
2. copies the point from the primary S3 server to the secondary with the copier;
3. stops the primary server, deletes the cluster and removes the plaintext capture;
4. restores from the secondary server in a clean directory, over TLS, with a read-only credential and the escrowed key;
5. replays the point into a new PostgreSQL server and queries that server: the two committed orders must be there,
   the rolled-back one not;
6. prints the point ID and the time from loss to that query, and cleans up.

The test exercises the recovery data path. Other tests cover chart installation, controller scheduling and cloud
retention enforcement.

## Hand the recovery to another operator

If a second operator is to perform steps 4 and 5 of the list above by hand, run the exercise with a handoff:

1. Add `YOINK_DRILL_HANDOFF=1` to the test command and run it. After the loss, the test prints the path of a temporary
   kit directory and waits up to 20 minutes. Leave the test running.

2. Give the operator the printed path and this section. The kit holds a lab escrow key, a read-only site key, a
   trusted CA certificate, the procedure declarations, the `yoink` binary and the credentials for the empty target.

3. As the operator, open a second shell under the same local account, so that you can read the kit and reach the
   container engine.

4. Set `KIT` to the printed absolute path:

    ```shell
    KIT=<printed path>
    ```

5. Restore the point, replay it into the empty target, query the target and mark the recovery complete:

    ```shell
    (
      set -eu
      . "$KIT/lab.env"
      export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
      export KUBECONFIG="$KIT/no-cluster"
      cd "$(mktemp -d "$KIT/recovery.XXXXXX")"
      SSL_CERT_FILE="$KIT/store-ca.pem" "$KIT/yoink" --offline restore shop/orders \
        --region-endpoint "region-b=$ENDPOINT" --s3-path-style --bucket region-b/b-r30 \
        --object-bucket region-b/b-r60 --identity "$KIT/escrow.key" --to .
      "$KIT/yoink" --offline replay ./*.tar --in . --catalog "$KIT/declarations.yaml" \
        --worker "$KIT/yoink" --engine "$ENGINE" --network "$NETWORK" \
        --bind "targetWriter=$KIT/target.env" --bind "targetReader=$KIT/target.env" --value database=restored
      "$ENGINE" exec "$TARGET" psql -X -At -v ON_ERROR_STOP=1 -U postgres -d restored \
        -c 'SELECT id, cents FROM orders ORDER BY id'
      touch "$KIT/complete"
    )
    ```

    A correct result is the two rows `1|125` and `2|375`.

6. In the first shell, read the test's result. The test queries the target itself before it reports success, and the
   elapsed time it prints includes the handoff.

7. Record the commit SHA, the point ID, the elapsed time and any instruction that was unclear in the exercise's
   record.

## If it fails

| What you see | Cause | Fix |
| --- | --- | --- |
| The test is skipped | `YOINK_KIND_LAB=1` or `YOINK_PROCEDURE_IMAGES=1` is not set | Set both, as in the command of step 1 |
| `operator did not finish within 20 minutes` | The file `$KIT/complete` did not appear in time | Run the exercise again; the operator's last command creates the file |
| `recovered ledger rows: …` | The target does not hold exactly the rows `1\|125` and `2\|375` | Read the output of the restore and replay commands above the failure |

## Related

- [Restore without the cluster](restore-without-the-cluster.md): the same recovery against your own stores.
- [Replay a point](replay-a-point.md): what `yoink --offline replay` does with a restored point.
- [PostgreSQL procedure](../../procedures/postgres/README.md): the procedure the exercise captures and replays.
- [Quickstart](../quickstart.md): the lab that installs the whole platform on kind.
