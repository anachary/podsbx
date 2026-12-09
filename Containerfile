FROM registry.fedoraproject.org/fedora:latest
RUN dnf -y install git nodejs npm python3 ripgrep jq which procps-ng && dnf clean all
RUN npm i -g @anthropic-ai/claude-code @openai/codex opencode-ai && npm cache clean --force
RUN mkdir -p /home/agent /workspace && chmod 0777 /home/agent /workspace
ENV HOME=/home/agent
WORKDIR /workspace
CMD ["bash"]
