# hello-site: a TxCo package

The smallest website: one page and one rule.

| Path | What it is |
|---|---|
| `OPS/site/FILES/index.html` | The page, served at `/` |
| `OPS/site/900900/not-found.txcl` | A plain 404 for every path that is not a file |

A file in `FILES/` is served before any rule runs, so the rule only sees
requests for paths that do not exist. A stack needs at least one rule, and
this is it.

## Use it

```sh
txco install hello-site --as site    # writes OPS/site/; contacts no chassis
txco apply                           # deploys, and prints the site's address
```

Then edit `OPS/site/FILES/index.html` and run `txco apply` again. Add more
pages, images and stylesheets beside it: `FILES/about.html` is served at
`/about`.

## Check it first

```sh
txco package validate ./examples/packages/hello-site
txco install dir:./examples/packages/hello-site --as site --dry-run
```

## Next

For a site built with a framework, see the SvelteKit adapter in
`sdk/svelte-adapter-thankscomputer/`. For a page that stores or sends
something, add rules at a scope below 900900.
