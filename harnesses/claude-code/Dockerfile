# Claude Code on top of a language image (BASE is psts-lang-<language>).
# The binary is installed system-wide. The agent runs as root, which Claude
# Code allows with --dangerously-skip-permissions only when IS_SANDBOX is set.
ARG BASE
FROM ${BASE}
ARG CLAUDE_CODE_VERSION=2.1.355
RUN curl -fsSL https://claude.ai/install.sh | bash -s ${CLAUDE_CODE_VERSION} \
 && cp -L /root/.local/bin/claude /usr/local/bin/claude \
 && chmod 755 /usr/local/bin/claude \
 && claude --version
