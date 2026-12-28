# Run the console

This guide shows how to deploy the console (`yoink web`) with the chart, for one cluster or for a fleet, and how to
turn on the actions that start and stop runs and preserve points. Do this once per installation, after the platform itself is installed.
The pages, URLs, rights and API of the console are listed in [web status and API](../reference/web-status-and-api.md).

## Before you start

- The platform is installed with the chart ([install](install.md)), and you may change its values.
- Your hosting has an internal ingress that signs a person in and passes that person's Kubernetes-audience token to
  the console as `Authorization: Bearer`. The console has no sign-in of its own.
- The cluster's API accepts those tokens. For a fleet console, every cluster's API accepts them.
- For a fleet console: each cluster's name, the HTTPS origin of its Kubernetes API and its CA bundle as base64 PEM.

## Deploy a cluster's console

1. Set the console's values. `web.namespace` is optional: it names a namespace of the console's own, which the chart
   creates, so that the sign-in and the ingress need no access to the platform's namespace.

    ```yaml
    web:
      enabled: true
      namespace: <console namespace>
      ingress:
        enabled: true
        className: <ingress class>
        host: <console host>
        annotations: {}                 # your ingress's sign-in annotations
        tls: []
    ```

2. Apply the chart ([upgrade](upgrade.md)). The chart runs `yoink web --cluster <cluster.name>` as the Deployment
   `backup-web` behind the Service `web.service.name` (default `backup-web`), mounts the cluster's `kube-root-ca.crt`
   ConfigMap at `/etc/yoink/kubernetes` and disables ServiceAccount token automounting.
3. If you run the console without the chart, mount the cluster's `kube-root-ca.crt` ConfigMap at the path of
   `--kube-ca` (default `/etc/yoink/kubernetes/ca.crt`) and disable ServiceAccount token automounting yourself.
4. Open `https://<console host>/` and sign in. You see the Overview with the data sets you may read. A person who may
   read one namespace only enters that namespace at the access prompt.

## Deploy a fleet console

1. List the clusters in the values of the one installation that serves the fleet console:

    ```yaml
    web:
      fleet:
        enabled: true
        clusters:
          - {name: region-a, server: "https://api.region-a.example.com:6443", caData: <base64 PEM>}
        kubeContextFormat: ""           # such as ops-%s: the kubeconfig context the copied commands name
        logExplore: {}                  # such as {origin: https://grafana.example.com, dataSource: loki}
    ```

2. Apply the chart. The chart renders the inventory into the ConfigMap `yoink-fleet` and runs
   `yoink web --fleet /etc/yoink/clusters.json`.
3. Open `https://<console host>/`. You see every cluster's data sets, and each data set links to its cluster under
   `/clusters/<name>/`. A cluster the console cannot reach is named as such, apart from the others' results.

## Turn on the actions

Without these values the console only reads.

1. Set the actions' values:

    ```yaml
    web:
      enableJobs: true
      jobOrigin: https://<console host>   # the console's external origin; the browser forms need it
      rightHolders:                       # optional: the group a form names to a person who lacks a right
        create backups.backup.yoink-backup.org: backup-operators
        create restores.backup.yoink-backup.org: backup-operators
    ```

2. With `web.replicas` over 1, create a Secret with a random key in the console's namespace and name it:

    ```shell
    kubectl -n <console namespace> create secret generic <name> --from-literal=key="$(openssl rand -hex 32)"
    ```

    ```yaml
    web:
      confirmationKeySecret: <name>     # signs the confirmations of the actions that plan first
    ```

3. Apply the chart.
4. Open a data set's page. You see **Back up now**, **Test a restore**, **Restore a separate copy**,
   **Preserve a point** and **Recover** in its header. Each form says whether you may send it.

## If it fails

- **The console answers 401.** The ingress does not pass the person's token, or the cluster's API
  does not accept it. Check the sign-in's audience against the API's.
- **A page says that a kind is not readable.** The signed-in person lacks the right the page names; the
  [rights table](../reference/web-status-and-api.md#rights-the-console-reads-with) lists what each view needs.
- **The forms are missing or refused.** `web.enableJobs` is off, or `web.jobOrigin` is not exactly the origin the
  browser sends.
- **A form says that the console is not told who holds a right.** `web.rightHolders` has no entry for that right.
- **The fleet console is unavailable.** Use a separate recovery environment and the offline CLI
  ([restore without the cluster](restore-without-the-cluster.md)).

## Related

- [Web status and API](../reference/web-status-and-api.md)
- [Back up and test now](back-up-and-test-now.md)
- [Monitor](monitor.md)
