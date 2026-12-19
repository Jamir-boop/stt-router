# Product

<!-- impeccable:product-schema 1 -->

## Platform

web

## Users
One owner who self-hosts the router on a Linux desktop and reaches the dashboard on the same desktop and on a phone over the LAN. They open it when a dictation fails or is slow, or to change which provider serves first.

Agents (Claude Code and similar) are not the dashboard's audience: they use the management API and should get a CLI. (Owner, 2026-12-18.)

## Product Purpose
stt-router is a self-hosted router at 127.0.0.1:8330 that serves OpenAI-style speech-to-text (`POST /v1/audio/transcriptions`) and transcript cleanup (`POST /v1/chat/completions`) to local clients (desktop dictation, a phone dictation app, OpenWhispr, a voice-note bot). Each model name is a chain of steps (provider + upstream model); each provider has accounts (API keys). The router fails over on 429, 5xx and timeouts and keeps cooldowns. Success: dictation never fails while any account can serve it, and when it does fail the owner sees why in seconds and can fix it in one action.

## Positioning
Free-tier rotation across many providers and keys, with honest per-account and per-model state, in one small Go binary with no cloud.

## Operating Context
Glanced at between other work, often after a failed dictation; sometimes on a phone. Typical actions: see what is serving now, see what is cooling down or broken and why, move a step up or down, disable or reset an account, add a key, find a failed request. Rare actions: add a model or provider account, create a client key.

## Capabilities and Constraints
- Dashboard is one embedded HTML file served by the Go binary; no framework, no build step, no external requests.
- Data: `/api/status` (providers, accounts, chat model state, models with kind speech/chat, totals, client keys) and `/api/logs` (request log with an attempt trail); management actions through the same API with a management key.
- Two routing kinds share the page: speech (`auto`, ...) and cleanup chat (`cleanup`).
- Keys are never shown, only the last 4 characters.
- Terminology: Model (name clients send), Step, Chain, Provider, Account, Client key.

## Brand Commitments
The owner's visual system is the Palatine Labs Control Room (Jupiter). The dashboard adopts it (owner, 2026-12-18). See DESIGN.md.

## Evidence on Hand
Synthetic fixture data only for design work; real keys, hosts and transcripts never appear in mocks or reviews.

## Product Principles
1. Answer "is it working, and if not, why" before anything else.
2. One action fixes one problem, next to the problem.
3. Rare configuration stays out of the way of daily status.
4. The page is for humans; agents use the API or a CLI.

## Accessibility & Inclusion
WCAG 2.2 AA: keyboard paths for every action, status as shape plus word, 4.5:1 text.
