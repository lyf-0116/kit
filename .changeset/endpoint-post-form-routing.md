---
'@sveltejs/kit': patch
---

fix: route no-JS `POST` form submissions to a sibling `+server.js` `POST` handler when the page has no actions, instead of responding with a 405. The `Accept` header and the `x-sveltekit-action` header only disambiguate when both the endpoint and the page actions can handle the request. `OPTIONS` responses and 405 `Allow` headers for the same route now advertise the same set of methods
