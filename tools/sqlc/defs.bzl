"""sqlc toolchain and code generation rule."""

_TOOLCHAIN_TYPE = "//tools/sqlc:toolchain_type"

def _sqlc_toolchain_impl(ctx):
    return [platform_common.ToolchainInfo(sqlc = ctx.file.sqlc)]

sqlc_toolchain = rule(
    implementation = _sqlc_toolchain_impl,
    doc = "Provides a prebuilt sqlc binary for one execution platform.",
    attrs = {
        "sqlc": attr.label(
            mandatory = True,
            allow_single_file = True,
            cfg = "exec",
            doc = "The sqlc executable.",
        ),
    },
)

def _sqlc_generate_impl(ctx):
    sqlc = ctx.toolchains[_TOOLCHAIN_TYPE].sqlc
    config = ctx.file.config
    outs = [ctx.actions.declare_file(o) for o in ctx.attr.outs]
    inputs = [config] + ctx.files.srcs

    # Inputs are copied into a scratch tree with their execroot-relative paths,
    # so the relative paths in sqlc.yaml resolve exactly as in the source tree
    # and sqlc never writes next to the real sources (non-sandboxed strategies
    # would otherwise leak `sqlcdb/` into the workspace).
    gen_dir = config.dirname + "/sqlcdb" if config.dirname else "sqlcdb"
    cmd = [
        "set -euo pipefail",
        'EXECROOT="$PWD"',
        'WORK="$(mktemp -d)"',
        'trap \'rm -rf "$WORK"\' EXIT',
    ]
    for f in inputs:
        cmd.append('mkdir -p "$WORK/$(dirname {p})" && cp {p} "$WORK/{p}"'.format(p = f.path))
    cmd.append('(cd "$WORK" && "$EXECROOT/{sqlc}" generate -f {config})'.format(
        sqlc = sqlc.path,
        config = config.path,
    ))
    for o in outs:
        cmd.append('cp "$WORK/{gen}/{name}" {out}'.format(
            gen = gen_dir,
            name = o.basename,
            out = o.path,
        ))

    ctx.actions.run_shell(
        inputs = inputs,
        tools = [sqlc],
        outputs = outs,
        command = "\n".join(cmd),
        mnemonic = "SqlcGenerate",
        progress_message = "Generating sqlc code for %{label}",
        toolchain = _TOOLCHAIN_TYPE,
    )
    return [DefaultInfo(files = depset(outs))]

sqlc_generate = rule(
    implementation = _sqlc_generate_impl,
    doc = "Runs `sqlc generate` on a sqlc.yaml whose Go output dir is `sqlcdb`, exposing the listed files.",
    attrs = {
        "config": attr.label(
            mandatory = True,
            allow_single_file = [".yaml", ".yml", ".json"],
            doc = "The sqlc config file.",
        ),
        "srcs": attr.label_list(
            allow_files = [".sql"],
            doc = "Query and schema (migration) files referenced by the config.",
        ),
        "outs": attr.string_list(
            mandatory = True,
            doc = "Output paths, relative to the package, for files generated into `<config dir>/sqlcdb`; " +
                  "only the basename is matched (e.g. sqlcdb/db.go). Keep them under sqlcdb/ so gazelle " +
                  "doesn't add them to the enclosing package's go_library.",
        ),
    },
    toolchains = [_TOOLCHAIN_TYPE],
)
