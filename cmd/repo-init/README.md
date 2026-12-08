# repo-init

The `repo-init` component allows a user to on-board a new repository to the CI Test Platform.

When `repo-init` copies a Tide query from a template repository, the generated shard keeps its references to presets in the main Prow configuration.

## CLI

To run the tool in CLI mode, execute

```shell
repo-init --release-repo=/path/to/release/repo
```
