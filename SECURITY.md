# Security

limctl is alpha software. It runs on your computer, listens only on `localhost`, and asks for a sign-in code.

**Found a hole?** Please do not open a public issue. Use "Report a vulnerability" on the repository's Security tab. Say which version (`limctl version`), what you did and what happened. Leave out prompts, code, login codes and tokens.

What counts most: anything that lets a web page, another user or an agent read limctl's data, approve a request, or leave the sandbox for isolated commands. What the sandbox does and does not promise is in [docs/ISOLATION.md](docs/ISOLATION.md).
