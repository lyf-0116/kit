---
'@sveltejs/kit': patch
---

fix: avoid falsely reporting routes as not prerendered when a different path maps to the same file, and check fragment links against pages regardless of trailing slash
