# Third-party notices

AutoHoster itself is licensed under AGPL-3.0 ([`LICENSE`](LICENSE)). It includes the following third-party data in its source and binary.
Go module dependencies keep their own licenses (see `backend/go.mod`).

## htmx and its SSE extension

- Files: `backend/internal/web/static/htmx.min.js` (htmx 2.0.11) and
  `backend/internal/web/static/htmx-sse.js` (htmx-ext-sse 2.2.4, `dist/sse.js`)
- Source: the npm packages `htmx.org` and `htmx-ext-sse`, checked against npm's SHA-512
- License: Zero-Clause BSD, texts in `backend/internal/web/licenses/`

## Common-password list

- File: `backend/internal/auth/common-passwords.txt.gz`
- Source: Django 6.1.4, `django/contrib/auth/common-passwords.txt.gz`
- License: BSD 3-Clause, full text in `backend/internal/auth/common-passwords.LICENSE`
- Copyright (c) Django Software Foundation and individual contributors.
