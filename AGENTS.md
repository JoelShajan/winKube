# winKube project instructions

## Writing and code review

- Use plain technical English. Follow ASD-STE100 for about 80% of the prose. Preserve exact technical names.
- Use short sentences and active verbs. Give one instruction per step.
- Avoid formulaic contrasts and repetitive three-part lists.
- Prioritize maintainability. Give each module one clear responsibility. Keep platform-specific code at the boundary.
- Clean up processes and temporary files that you create. Preserve the user's files and existing cluster configuration.

## Project boundary

Build a native Windows control plane. Run upstream components as Windows processes. Keep the control plane outside containers. The control plane must work without a VM, WSL or Docker.
Use upstream components unchanged. Never patch upstream source or binaries, maintain a fork, or apply a build-time overlay. Use released binaries or build pinned upstream source. Configure components through supported options and public interfaces. If a replacement requires an upstream change, keep the winKube implementation. Apply this rule to prototypes and releases. See [decision 041](DECISIONS.md#upstream).
Keep winELF independent. Keep Pod translation, probes and reconciliation in the worker. Use the CRI v1 service contracts under upstream/internal/contract. Isolate Docker access in its provider. Never put image-specific logic in the worker or supervisor. Examples belong in manifests.
Keep Service discovery and DNS planning independent of the provider. Test Pod IP and Service isolation across two simultaneous labs.
Run the packaged Docker workload suite on an isolated Windows profile. Keep user clusters running. Test provider capabilities and reject unsupported settings explicitly.

## Development

- Follow [the release plan](ROADMAP.md). Stay on 0.9.x for the public preview. The owner decides when to move to 1.0.0.
- Commit and push each verified milestone to GitHub. Review the diff before each push. Run the local checks in CONTRIBUTING.md. Verify the Windows and Website workflows on GitHub before a release. Publish only verified prereleases and report the package registry status separately.
- Keep the site in `website/`. GitHub Pages publishes the tested site from `main`. Keep package registry publication separate and obtain the owner's approval before publishing to a registry.

- Follow the code documentation guidance in CONTRIBUTING.md. Keep package contracts and safety comments current when behavior changes.
- Use stable Rust and Cargo conventions. Keep Cargo.lock and the upstream Go module checksums under version control.
- Keep dependencies small. Pin upstream versions and verify downloaded artifacts before use.
- Isolate unsafe code. Document each safety invariant. Check all OS errors that affect correctness.
- Bind local services to loopback. Keep credentials out of logs and source control. Use a dedicated kubeconfig.
- Run the applicable checks in CONTRIBUTING.md. Add tests for the behavior you change. Record any checks that could not run.
- Start the README and website with what winKube is and what users can do with it. Keep both concise. Put contributor instructions and internal plans in separate documents.
- Every development cycle must include a documentation review. Check README.md for user-facing changes, ARCHITECTURE.md for changes to component boundaries and DECISIONS.md for new engineering decisions. Review docs/ and the website when commands, examples or limitations change. Edit only the files affected by the change. Revise this file when development rules change.
- Treat docs/feasibility.md as historical research. The current project decisions take precedence.
