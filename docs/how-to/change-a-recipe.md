# Change a recipe

This guide shows how to fit a shipped [recipe](../recipes.md) to your hosting through the chart's values: change some
of its entries, opt out of it, or copy it and make it your own. Do it before you install the chart, because the
recipes name placeholder kinds such as `stores.example.com/v1 PostgreSQLDatabase`, and whenever your hosting's kinds,
Secrets or tools differ from what a recipe declares.

## Before you start

- The values file of your release, and the right to install or upgrade the release.
- The recipe's page, linked from the [table of recipes](../recipes.md#recipes-in-this-repository): it says which
  placeholders the recipe holds and where to start changing it.
- The recipe's file, `deploy/charts/yoink/recipes/<name>.yaml`, for the names of its entries.

Choose by what you need:

| You want to | Do |
| --- | --- |
| Set a few keys, such as the kind of store, and keep taking the recipe's updates | [Change entries](#change-entries-of-a-recipe) |
| Not install a recipe at all | [Opt out](#opt-out-of-a-recipe) |
| Remove a key of an entry, or change the recipe wholesale | [Copy the recipe](#copy-a-recipe) |

## Change entries of a recipe

1. In the recipe's file, find the entry to change and note its section of `procedureCatalog` and its name.

2. In your values, write an entry of the same name in the same section, with only the keys that differ. For example,
   to set the kind of store a procedure backs up:

    ```yaml
    procedureCatalog:
      sharedProcedures:
        postgres-logical-v2:
          # replaces the recipe's list; every other key of the procedure stays the recipe's
          subjectTypes: [{apiVersion: <group>/<version>, kind: <kind>}]
    ```

3. If the value you change is a list, give the whole list: to change one step of an action, give the action's whole
   list of steps. The chart merges maps and replaces every other value
   ([how your values merge](../recipes.md#how-your-values-merge-over-a-recipe)).

4. Install or upgrade the release with your values ([install](install.md), [upgrade](upgrade.md)).

5. Read the changed resource, which is named after the entry's key:

    ```shell
    kubectl get clusterbackupprocedure postgres-logical-v2 -o yaml
    ```

    A correct result shows your value for the keys you set and the recipe's values for every other key.

## Opt out of a recipe

1. In the [table of recipes](../recipes.md#recipes-in-this-repository), find every recipe that requires the one you
   opt out of. Opt out of those too, or keep the recipe.

2. Set `enabled: false` for each recipe you do not want:

    ```yaml
    recipes:
      object-sets: {enabled: false}
      opentofu-states: {enabled: false}
    ```

3. Install or upgrade the release with your values ([install](install.md), [upgrade](upgrade.md)). A correct result is a rendering without
   error, and the recipe's resources are gone from the cluster.

## Copy a recipe

1. Opt out of the recipe, as above.

2. Copy the entries of the recipe's file into the `procedureCatalog` of your values.

3. If DataSets, enrollment policies or plans already name the recipe's entries, keep the recipe's names. Otherwise
   give the entries names of your own.

4. Change the copy as you need, and install or upgrade the release with your values ([install](install.md),
   [upgrade](upgrade.md)).

The copy is then yours: a chart upgrade no longer changes it. Take new image digests and script fixes from the recipe
file yourself after each chart upgrade.

## If it fails

| What you see | Cause | Fix |
| --- | --- | --- |
| Rendering fails with `recipes.<a> requires recipes.<b>, which is not enabled` | You opted out of recipe `<b>`, whose entries the enabled recipe `<a>` uses | Opt out of `<a>` too, or keep `<b>` |
| A step or another list item of the recipe is gone after your change | A list of yours replaced the recipe's whole list | Give the complete list in your entry |
| A key you left out of your entry still has the recipe's value | An entry of yours cannot remove a key | [Copy the recipe](#copy-a-recipe) and leave the key out of the copy |

## Related

- [Recipes](../recipes.md): the shipped recipes, and how the chart installs and merges them.
- [Write a procedure](../write-a-procedure.md): a procedure of your own, built piece by piece.
- [Procedures](../procedures.md): why a recipe has no standing that your own procedure lacks.
