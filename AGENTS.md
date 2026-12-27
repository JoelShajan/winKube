# winKube project instructions

## User preferences

- Use plain technical English. Follow ASD-STE100 for about 80% of the prose. Preserve exact technical names.
- Use short sentences and active verbs. Give one instruction per step.
- Avoid formulaic contrasts and repetitive three-part lists.
- Prioritize maintainability. Give each module one clear responsibility. Keep platform-specific code at the boundary.
- Clean up processes and temporary files that you create. Preserve the user's files and existing cluster configuration.

## Project boundary

Build a native Windows control plane. Run upstream components as Windows processes. Keep the control plane outside containers. The control plane must work without a VM, WSL or Docker.
Keep winELF independent. Optional engines can serve workloads. Describe the Hello World worker as a single-use demo. It cannot run arbitrary Pods. Never treat a scheduling fixture as evidence of a running container.
Use the worker Runtime interface for persistent workloads. Keep Docker-specific code in its adapter. Run the end-to-end Nginx check against the packaged Windows release with a local Linux Docker engine. Test in an isolated state directory. Leave user clusters running.

## Development

- Commit and push each verified milestone to the private GitHub repository. Review the diff before each push. Check the GitHub Actions result. Fix a failed check before release.
- Keep the website in this repository. Do not enable Pages or publish to a public registry without the user's approval.

- Use stable Rust and Cargo conventions. Keep Cargo.lock and the upstream Go module checksums under version control.
- Keep dependencies small. Document any upstream patch, its version and a removal condition.
- Isolate unsafe code. Document each safety invariant. Check all OS errors that affect correctness.
- Bind local services to loopback. Keep credentials out of logs and source control. Use a dedicated kubeconfig.
- Run the applicable checks in CONTRIBUTING.md. Add tests for the behavior you change. Record any checks that could not run.
- Start the README and website with what winKube is and what users can do with it. Keep both concise. Put contributor instructions and internal plans in separate documents.
- Update README.md when commands or requirements change. Keep ARCHITECTURE.md aligned with the code. Record significant decisions in DECISIONS.md. Revise this file when development rules change.
- Treat docs/feasibility.md as historical research. The current project decisions take precedence.
