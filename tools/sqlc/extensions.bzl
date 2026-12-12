"""Module extension that downloads prebuilt sqlc binaries, one repo per platform."""

load("@bazel_tools//tools/build_defs/repo:http.bzl", "http_archive")

# sha256 of each release archive, keyed by version then by <os>_<arch>.
# Bumping the version without adding hashes here fails the build.
_SHA256 = {
    "1.31.1": {
        "darwin_arm64": "21602158c99eb1f2bae197a66abfb1941d1e9e50b23125bb193349c6b1acc71e",
        "linux_arm64": "b7cae247740d0c51a1e657479e5b2d21e6fef428f596682a01bc55bf4ab8a23d",
        "linux_amd64": "497ae4fcdfa64c5b0c311ffe4c2bd991e43991e82e5367792ed78bc2dca27354",
    },
}

_URL = "https://github.com/sqlc-dev/sqlc/releases/download/v{version}/sqlc_{version}_{platform}.tar.gz"

_BUILD = """\
exports_files(["sqlc"])
"""

def _sqlc_impl(module_ctx):
    versions = []
    for mod in module_ctx.modules:
        for tag in mod.tags.toolchain:
            if tag.version not in versions:
                versions.append(tag.version)
    if len(versions) == 0:
        fail("sqlc: no sqlc.toolchain(version = ...) tag was given")
    if len(versions) > 1:
        fail("sqlc: conflicting versions requested: {}".format(versions))
    version = versions[0]

    hashes = _SHA256.get(version)
    if hashes == None:
        fail("sqlc: no sha256 hashes known for version {}; add them to tools/sqlc/extensions.bzl".format(version))

    for platform, sha256 in hashes.items():
        http_archive(
            name = "sqlc_" + platform,
            urls = [_URL.format(version = version, platform = platform)],
            sha256 = sha256,
            build_file_content = _BUILD,
        )

    return module_ctx.extension_metadata(reproducible = True)

_toolchain_tag = tag_class(attrs = {
    "version": attr.string(mandatory = True, doc = "sqlc release version, e.g. 1.31.1"),
})

sqlc = module_extension(
    implementation = _sqlc_impl,
    tag_classes = {"toolchain": _toolchain_tag},
)
