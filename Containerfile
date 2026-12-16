FROM registry.fedoraproject.org/fedora:latest
RUN dnf -y install git nodejs npm python3 ripgrep jq which procps-ng socat && dnf clean all
RUN npm i -g @anthropic-ai/claude-code @openai/codex opencode-ai && npm cache clean --force
# The first-start screen of claude checks api.anthropic.com directly, which a sandbox blocks.
RUN mkdir -p /home/agent /workspace && echo '{"hasCompletedOnboarding":true}' > /home/agent/.claude.json && \
    chmod 0777 /home/agent /workspace && chmod 0666 /home/agent/.claude.json
ENV HOME=/home/agent
WORKDIR /workspace
CMD ["bash"]
