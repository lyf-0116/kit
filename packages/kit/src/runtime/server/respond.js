/** @import { SSRNode } from 'types' */
import { DEV } from 'esm-env';
import { text } from '@sveltejs/kit';
import { Redirect, SvelteKitError } from '@sveltejs/kit/internal';
import {
	merge_tracing,
	otel,
	record_span,
	with_request_store
} from '@sveltejs/kit/internal/server';
import { base, app_dir } from '#app/paths';
import { ENDPOINT_METHODS } from '../../constants.js';
import { is_endpoint_request, prefers_endpoint, render_endpoint } from './endpoint.js';
import { render_page } from './page/index.js';
import { render_response } from './page/render.js';
import { get_self_origin, is_csrf_forbidden, is_remote_forbidden } from './csrf.js';
import {
	allowed_methods,
	has_prerendered_path,
	method_not_allowed,
	redirect_response
} from './utils.js';
import {
	decode_pathname,
	disable_search,
	normalize_path,
	relative_pathname
} from '../../utils/url.js';
import { find_route } from '../../utils/routing.js';
import { redirect_json_response, render_data } from './data/index.js';
import { add_cookies_to_headers, get_cookies } from './cookie.js';
import { create_fetch } from './fetch.js';
import { PageNodes } from '../../utils/page_nodes.js';
import { validate_server_exports } from '../../utils/exports.js';
import { action_json_redirect, is_action_json_request } from './page/actions.js';
import { INVALIDATED_PARAM, TRAILING_SLASH_PARAM } from '../shared.js';
import { get_public_env } from './env_module.js';
import { resolve_route, resolve_route_by_id } from './page/server_routing.js';
import { validateHeaders } from './validate-headers.js';
import {
	add_data_suffix,
	add_resolution_suffix,
	extract_route_id,
	has_data_suffix,
	has_resolution_suffix,
	is_route_id_resolution_path,
	strip_data_suffix,
	strip_resolution_suffix
} from '../pathname.js';
import { server_data_serializer } from './page/data_serializer.js';
import { get_remote_id, handle_remote_call } from './remote-functions.js';
import { hooks, manifest } from './internal.js';
import { options } from '<sveltekit:generated>/server.js';
import { respond_with_error, handle_fatal_error } from './page/respond_with_error.js';
import * as e from '../../messages/server-errors.js';

/** @type {import('types').RequiredResolveOptions['transformPageChunk']} */
const default_transform = ({ html }) => html;

/** @type {import('types').RequiredResolveOptions['filterSerializedResponseHeaders']} */
const default_filter = () => false;

/** @type {import('types').RequiredResolveOptions['preload']} */
const default_preload = ({ type }) => type === 'js' || type === 'css';

// `Sec-Fetch-Dest` values for subresource requests that can never render an HTML error page
// https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Sec-Fetch-Dest
const non_html_fetch_destinations = new Set([
	'audio',
	'audioworklet',
	'font',
	'image',
	'json',
	'manifest',
	'paintworklet',
	'report',
	'script',
	'serviceworker',
	'sharedworker',
	'style',
	'track',
	'video',
	'webidentity',
	'worker',
	'xslt'
]);

const page_methods = new Set(['GET', 'HEAD', 'POST']);

const allowed_page_methods = new Set(['GET', 'HEAD', 'OPTIONS']);

// page methods keep their traditional `Allow` order, followed by any methods
// only available on a sibling `+server.js` endpoint
const allow_method_order = [...new Set(['GET', 'HEAD', 'OPTIONS', 'POST', ...ENDPOINT_METHODS])];

/**
 * The methods advertised in the `Allow` header for a route that renders a page.
 * When the route also has a sibling `+server.js` endpoint, its handlers are
 * advertised too, so OPTIONS responses and 405 responses stay in sync and a
 * client retrying with an allowed method doesn't hit another 405.
 *
 * @param {import('types').PageNodeIndexes} page
 * @param {import('types').SSREndpoint | undefined} endpoint
 * @returns {Promise<string[]>}
 */
async function get_route_allowed_methods(page, endpoint) {
	/** @type {Set<string>} */
	const methods = new Set(allowed_page_methods);

	const node = await manifest.nodes[page.leaf]();
	if (node?.server?.actions) {
		methods.add('POST');
	}

	if (endpoint) {
		for (const method of allowed_methods(endpoint)) {
			methods.add(method);
		}
	}

	return allow_method_order.filter((method) => methods.has(method));
}

export const respond = propagate_context(internal_respond);

/**
 * @param {Request} request
 * @param {import('types').RequestState} state
 * @returns {Promise<Response>}
 */
export async function internal_respond(request, state) {
	/** URL but stripped from the potential `/__data.json` suffix and its search param  */
	const url = new URL(request.url);

	const is_route_resolution_request = has_resolution_suffix(url.pathname);
	const is_data_request = has_data_suffix(url.pathname);
	const remote_id = get_remote_id(url);

	if (!__SVELTEKIT_DEV__) {
		const request_origin = request.headers.get('origin');
		const self_origin = get_self_origin(__SVELTEKIT_PATHS_ORIGIN__, url.origin);

		if (remote_id) {
			if (
				is_remote_forbidden({
					request,
					request_origin,
					self_origin
				})
			) {
				const message = 'Cross-site remote requests are forbidden';
				return Response.json({ message }, { status: 403 });
			}
		} else if (__SVELTEKIT_CSRF_CHECK_ORIGIN__) {
			const forbidden = is_csrf_forbidden({
				request,
				request_origin,
				self_origin,
				trusted_origins: options.csrf_trusted_origins
			});

			if (forbidden) {
				const message = `Cross-site ${request.method} form submissions are forbidden`;
				const opts = { status: 403 };

				if (request.headers.get('accept') === 'application/json') {
					return Response.json({ message }, opts);
				}

				return text(message, opts);
			}
		}
	}

	if (__SVELTEKIT_HASH_ROUTING__ && url.pathname !== base + '/' && url.pathname !== '/[fallback]') {
		return text('Not found', { status: 404 });
	}

	/** @type {boolean[] | undefined} */
	let invalidated_data_nodes;

	let skip_route_resolution = false;

	/** Whether this is a `/${app_dir}/routes/<route_id>/__route.js` request, used by `preloadCode` */
	let is_route_id_resolution_request = false;

	if (is_route_resolution_request) {
		/**
		 * If the request is for a route resolution, first modify the URL, then continue as normal
		 * for path resolution, then return the route object as a JS file.
		 */
		url.pathname = strip_resolution_suffix(url.pathname);
		is_route_id_resolution_request = is_route_id_resolution_path(url.pathname);
	} else if (is_data_request) {
		url.pathname =
			strip_data_suffix(url.pathname) +
				(url.searchParams.get(TRAILING_SLASH_PARAM) === '1' ? '/' : '') || '/';
		url.searchParams.delete(TRAILING_SLASH_PARAM);
		invalidated_data_nodes = url.searchParams
			.get(INVALIDATED_PARAM)
			?.split('')
			.map((node) => node === '1');
		url.searchParams.delete(INVALIDATED_PARAM);
	} else if (remote_id) {
		// query clients don't send these headers, leaving `event.url` as the endpoint URL
		const pathname = request.headers.get('x-sveltekit-pathname');

		if (pathname === null) {
			skip_route_resolution = true;
		} else {
			url.pathname = pathname;
			url.search = request.headers.get('x-sveltekit-search') ?? '';
		}
	}

	for (const key of url.searchParams.keys()) {
		if (key.startsWith('x-sveltekit-')) {
			return text(`Cannot use reserved query parameter "${key}"`, { status: 400 });
		}
	}

	const headers = state.headers;

	const { cookies, new_cookies, get_cookie_header, set_internal, set_trailing_slash } = get_cookies(
		request,
		url
	);

	/** @type {import('@sveltejs/kit').RequestEvent} */
	const event = {
		cookies,
		// @ts-expect-error `fetch` needs to be created after the `event` itself
		fetch: null,
		getClientAddress:
			state.getClientAddress ||
			(() => {
				e.client_address_unsupported({ adapter: __SVELTEKIT_ADAPTER_NAME__ });
			}),
		locals: {},
		params: {},
		platform: state.emulator?.platform
			? await state.emulator.platform({
					config: {},
					prerender: !!state.prerendering?.fallback
				})
			: state.platform,
		request,
		route: { id: null },
		setHeaders: (new_headers) => {
			if (DEV) {
				validateHeaders(new_headers);
			}

			for (const key in new_headers) {
				const lower = key.toLowerCase();
				const value = new_headers[key];

				if (lower === 'set-cookie') {
					e.set_headers_cookie();
				} else if (lower in headers) {
					// appendHeaders-style for Server-Timing https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Server-Timing
					if (lower === 'server-timing') {
						headers[lower] += ', ' + value;
					} else {
						e.header_already_set({ name: key });
					}
				} else {
					headers[lower] = value;

					if (state.prerendering && lower === 'cache-control') {
						state.prerendering.cache = /** @type {string} */ (value);
					}
				}
			}
		},
		url,
		isDataRequest: is_data_request,
		isSubRequest: state.depth > 0,
		isRemoteRequest: !!remote_id
	};

	// @ts-expect-error this has to be assigned lazily
	event.fetch = create_fetch({
		event,
		state,
		get_cookie_header,
		set_internal
	});

	/** @type {string | null} */
	let resolved_path = url.pathname;

	// `reroute` hooks receive pathnames, so they must not run for route-ID resolution requests
	if (!remote_id && !is_route_id_resolution_request) {
		const prerendering_reroute_state = state.prerendering?.inside_reroute;
		try {
			// For the duration or a reroute, disable the prerendering state as reroute could call API endpoints
			// which would end up in the wrong logic path if not disabled.
			if (state.prerendering) state.prerendering.inside_reroute = true;

			// reroute could alter the given URL, so we pass a copy
			resolved_path =
				(await hooks.reroute({ url: new URL(url), fetch: event.fetch })) ?? url.pathname;

			if (!manifest.routes.length && resolved_path !== url.pathname) {
				state.rerouted_url = denormalise_url({
					request_url: request.url,
					resolved_path,
					is_data_request,
					is_route_resolution_request
				}).toString();
			}
		} catch {
			return text('Internal Server Error', {
				status: 500
			});
		} finally {
			if (state.prerendering) state.prerendering.inside_reroute = prerendering_reroute_state;
		}
	}

	/** @type {import('types').RequiredResolveOptions} */
	let resolve_opts = {
		transformPageChunk: default_transform,
		filterSerializedResponseHeaders: default_filter,
		preload: default_preload
	};

	/** @type {import('types').TrailingSlash} */
	let trailing_slash = 'never';

	/** @type {PageNodes | undefined} */
	let page_nodes;

	/** @type {import('types').SSRRoute | null} */
	let route = null;

	/** @type {string} */
	let decoded_pathname;

	try {
		resolved_path = decode_pathname(resolved_path);
		// `reroute` can turn a malformed pathname into a valid one, so this must be decoded separately
		decoded_pathname = decode_pathname(url.pathname);
	} catch {
		resolved_path = null;
		return await handle();
	}

	// try to serve the rerouted prerendered resource if it exists
	if (
		resolved_path !== decoded_pathname &&
		!state.prerendering?.fallback &&
		has_prerendered_path(resolved_path)
	) {
		const url = denormalise_url({
			request_url: request.url,
			resolved_path,
			is_data_request,
			is_route_resolution_request
		});

		try {
			// A spoofed request origin must not be able to redirect us to an internal resource.
			const response = await fetch(new Request(url, request), { redirect: 'manual' });

			// `fetch` automatically decodes the body, so we need to delete the related headers to not break the response
			// Also see https://github.com/sveltejs/kit/issues/12197 for more info (we should fix this more generally at some point)
			const headers = new Headers(response.headers);
			if (headers.has('content-encoding')) {
				headers.delete('content-encoding');
				headers.delete('content-length');
			}

			return new Response(response.body, {
				headers,
				status: response.status,
				statusText: response.statusText
			});
		} catch (error) {
			return await handle_fatal_error(event, state, error);
		}
	}

	if (base && !state.prerendering?.fallback) {
		if (!resolved_path.startsWith(base)) {
			return text('Not found', { status: 404 });
		}
		resolved_path = resolved_path.slice(base.length) || '/';
	}

	if (is_route_resolution_request) {
		if (is_route_id_resolution_request) {
			return resolve_route_by_id(extract_route_id(resolved_path), new URL(request.url));
		}

		return resolve_route(resolved_path, new URL(request.url));
	}

	if (resolved_path === `/${app_dir}/env.js`) {
		return get_public_env(request);
	}

	if (!remote_id && resolved_path.startsWith(`/${app_dir}`)) {
		// Ensure that 404'd static assets are not cached - some adapters might apply caching by default
		const headers = new Headers();
		headers.set('cache-control', 'public, max-age=0, must-revalidate');
		return text('Not found', { status: 404, headers });
	}

	if (!state.prerendering?.fallback && !skip_route_resolution) {
		try {
			const matchers = await manifest.matchers();
			const result = find_route(resolved_path, manifest.routes, matchers);

			if (result) {
				route = result.route;
				// @ts-expect-error this has to be assigned lazily
				event.route = { id: route.id };
				// @ts-expect-error this has to be assigned lazily
				event.params = result.params;
			}
		} catch (e) {
			return await handle_fatal_error(event, state, e);
		}
	}

	try {
		page_nodes = route?.page ? new PageNodes(await load_page_nodes(route.page)) : undefined;

		// determine whether we need to redirect to add/remove a trailing slash
		if (route && !remote_id) {
			// if `paths.base === '/a/b/c`, then the root route is `/a/b/c/`,
			// regardless of the `trailingSlash` route option
			if (url.pathname === base || url.pathname === base + '/') {
				trailing_slash = 'always';
			} else if (page_nodes) {
				if (DEV) {
					page_nodes.validate();
				}
				trailing_slash = page_nodes.trailing_slash();
			} else if (route.endpoint) {
				const node = await route.endpoint();
				trailing_slash = node.trailingSlash ?? 'never';
				if (DEV) {
					validate_server_exports(node, /** @type {string} */ (route.endpoint_id));
				}
			}

			if (!is_data_request) {
				const normalized = normalize_path(url.pathname, trailing_slash);

				if (normalized !== url.pathname && !state.prerendering?.fallback) {
					return new Response(undefined, {
						status: 308,
						headers: {
							'x-sveltekit-normalize': '1',
							// relative so (possibly invisible) path prefixes are preserved
							location:
								relative_pathname(url.pathname, normalized) + (url.search === '?' ? '' : url.search)
						}
					});
				}
			}

			if (state.before_handle || state.emulator?.platform) {
				let config = {};

				/** @type {import('types').PrerenderOption} */
				let prerender = false;

				if (route.endpoint) {
					const node = await route.endpoint();
					config = node.config ?? config;
					prerender = node.prerender ?? prerender;
				} else if (page_nodes) {
					config = page_nodes.get_config() ?? config;
					prerender = state.prerender_default = page_nodes.prerender();
				}

				if (state.emulator?.platform) {
					// @ts-expect-error this has to be assigned lazily
					event.platform = await state.emulator.platform({ config, prerender });
				}

				if (state.before_handle) {
					return await state.before_handle(event, config, prerender, handle);
				}
			}
		}

		return await handle();
	} catch (e) {
		if (e instanceof Redirect) {
			try {
				const response =
					is_data_request || remote_id
						? redirect_json_response(e)
						: route?.page && is_action_json_request(event)
							? action_json_redirect(e)
							: redirect_response(e.status, e.location);
				add_cookies_to_headers(response.headers, new_cookies.values());
				return response;
			} catch (err) {
				return await handle_fatal_error(event, state, err);
			}
		}
		return await handle_fatal_error(event, state, e);
	}

	async function handle() {
		set_trailing_slash(trailing_slash);

		if (state.prerendering && !state.prerendering.fallback && !state.prerendering.inside_reroute) {
			disable_search(url);
		}

		const response = await record_span({
			name: 'sveltekit.handle.root',
			attributes: {
				'http.route': event.route.id || 'unknown',
				'http.method': event.request.method,
				'http.url': event.url.href,
				'sveltekit.is_data_request': is_data_request,
				'sveltekit.is_sub_request': event.isSubRequest
			},
			fn: async (root_span) => {
				const traced_event = {
					...event,
					tracing: {
						enabled: __SVELTEKIT_SERVER_TRACING_ENABLED__,
						root: root_span,
						current: root_span
					}
				};

				return await with_request_store({ event: traced_event, state }, () =>
					hooks.handle({
						event: traced_event,
						resolve: (event, opts) => {
							return record_span({
								name: 'sveltekit.resolve',
								attributes: {
									'http.route': event.route.id || 'unknown'
								},
								fn: (resolve_span) => {
									// counter-intuitively, we need to clear the event, so that it's not
									// e.g. accessible when loading modules needed to handle the request
									return with_request_store(null, () =>
										resolve(merge_tracing(event, resolve_span), page_nodes, opts).then(
											(response) => {
												// If the route contains a page and an endpoint, the response depends on
												// the `accept` header, so we need to add a `Vary: Accept` header. This
												// happens here rather than inside `resolve` so that it covers every
												// response, including errors and those with `setHeaders` values
												const negotiated =
													(request.method === 'GET' || request.method === 'HEAD') &&
													!remote_id &&
													!!route?.page &&
													!!route.endpoint;

												if (negotiated) {
													// the returned response might have immutable headers,
													// so we have to clone them before trying to mutate them
													response = new Response(response.body, {
														status: response.status,
														statusText: response.statusText,
														headers: new Headers(response.headers)
													});
												}

												// add headers/cookies here, rather than inside `resolve`, so that we
												// can do it once for all responses instead of once per `return`
												for (const key in headers) {
													const value = headers[key];
													response.headers.set(key, /** @type {string} */ (value));
												}

												if (negotiated) {
													const vary = response.headers
														.get('vary')
														?.split(',')
														.map((v) => v.trim().toLowerCase());
													if (!(vary?.includes('accept') || vary?.includes('*'))) {
														response.headers.append('Vary', 'Accept');
													}
												}

												add_cookies_to_headers(response.headers, new_cookies.values());

												if (state.prerendering && event.route.id !== null) {
													response.headers.set('x-sveltekit-routeid', encodeURI(event.route.id));
												}

												resolve_span.setAttributes({
													'http.response.status_code': response.status,
													'http.response.body.size':
														response.headers.get('content-length') || 'unknown'
												});

												return response;
											}
										)
									);
								}
							});
						}
					})
				);
			}
		});

		// respond with 304 if etag matches
		if (response.status === 200 && response.headers.has('etag')) {
			let if_none_match_value = request.headers.get('if-none-match');

			// ignore W/ prefix https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/If-None-Match#directives
			if (if_none_match_value?.startsWith('W/"')) {
				if_none_match_value = if_none_match_value.substring(2);
			}

			const etag = /** @type {string} */ (response.headers.get('etag'));

			if (if_none_match_value === etag) {
				const headers = new Headers({ etag });

				// https://datatracker.ietf.org/doc/html/rfc7232#section-4.1
				for (const key of ['cache-control', 'content-location', 'date', 'expires', 'vary']) {
					const value = response.headers.get(key);
					if (value) headers.set(key, value);
				}

				for (const cookie of response.headers.getSetCookie()) {
					headers.append('set-cookie', cookie);
				}

				return new Response(undefined, {
					status: 304,
					headers
				});
			}
		}

		// Edge case: If user does `return Response(30x)` in handle hook while processing a data request,
		// we need to transform the redirect response to a corresponding JSON response.
		if (is_data_request && response.status >= 300 && response.status <= 308) {
			const location = response.headers.get('location');
			if (location) {
				return redirect_json_response(new Redirect(/** @type {any} */ (response.status), location));
			}
		}

		return response;
	}

	/**
	 * @param {import('@sveltejs/kit').RequestEvent} event
	 * @param {PageNodes | undefined} page_nodes
	 * @param {import('@sveltejs/kit/hooks').ResolveOptions} [opts]
	 */
	async function resolve(event, page_nodes, opts) {
		try {
			if (opts) {
				resolve_opts = {
					transformPageChunk: opts.transformPageChunk || default_transform,
					filterSerializedResponseHeaders: opts.filterSerializedResponseHeaders || default_filter,
					preload: opts.preload || default_preload
				};
			}

			if (resolved_path === null) {
				return await respond_with_error({
					event,
					state,
					error: new SvelteKitError(
						400,
						'Malformed URI',
						`Failed to decode URI: ${event.url.pathname}`
					),
					resolve_opts
				});
			}

			if (__SVELTEKIT_HASH_ROUTING__ || state.prerendering?.fallback) {
				return await render_response({
					event,
					state,
					page_config: { ssr: false, csr: true },
					status: 200,
					error: null,
					branch: [
						// include the root layout because it applies to every page
						{
							node: /** @type {SSRNode} */ (await manifest.nodes[0]()),
							data: null,
							server_data: null
						}
					],
					fetched: [],
					resolve_opts,
					data_serializer: server_data_serializer(event, state)
				});
			}

			if (remote_id) {
				return await handle_remote_call(event, state, remote_id);
			}

			if (route) {
				const method = /** @type {import('types').HttpMethod} */ (event.request.method);

				/** @type {Response} */
				let response;

				if (is_data_request) {
					response = await render_data(event, state, route, invalidated_data_nodes, trailing_slash);
				} else {
					// the endpoint module, loaded whenever it exists (outside prerendering)
					// so its handlers can also be advertised in the page's `Allow` header
					const endpoint =
						route.endpoint && (!route.page || !state.prerendering)
							? await route.endpoint()
							: undefined;

					/** @type {import('types').SSREndpoint | undefined} */
					let endpoint_handler;

					if (endpoint && (!route.page || method !== 'OPTIONS')) {
						if (!route.page) {
							endpoint_handler = endpoint;
						} else if (method === 'GET' || method === 'HEAD' || method === 'POST') {
							// the endpoint can only win over the page if it handles this method
							const endpoint_can_handle =
								method === 'POST'
									? !!(endpoint.POST || endpoint.fallback)
									: !!(endpoint.GET || endpoint.fallback || (method === 'HEAD' && endpoint.HEAD));

							if (!endpoint_can_handle) {
								// fall through to the page
							} else if (method === 'POST') {
								const node = await manifest.nodes[route.page.leaf]();
								const has_actions = !!node?.server?.actions;

								// endpoint without actions: the POST belongs to the endpoint,
								// even for no-JS `text/html` form submissions
								// endpoint plus actions: let Accept and the use:enhance header decide
								if (!has_actions || prefers_endpoint(event)) {
									endpoint_handler = endpoint;
								}
							} else if (is_endpoint_request(event)) {
								// GET/HEAD: keep the existing content negotiation
								endpoint_handler = endpoint;
							}
						} else {
							// methods that only apply to endpoints
							endpoint_handler = endpoint;
						}
					}

					if (endpoint_handler) {
						response = await render_endpoint(event, state, endpoint_handler);
					} else if (route.page) {
						if (!page_nodes) {
							throw new Error('page_nodes not found. This should never happen');
						} else if (page_methods.has(method)) {
							response = await render_page(event, state, route.page, page_nodes, resolve_opts);
						} else {
							// OPTIONS and 405 share the same source for their Allow header
							const allowed = await get_route_allowed_methods(route.page, endpoint);

							if (method === 'OPTIONS') {
								// This will deny CORS preflight requests implicitly because we don't
								// add the required CORS headers to the response.
								response = new Response(null, {
									status: 204,
									headers: {
										allow: allowed.join(', ')
									}
								});
							} else {
								response = method_not_allowed({}, method, allowed);
							}
						}
					} else {
						// a route will always have a page or an endpoint, but TypeScript doesn't know that
						throw new Error('Route is neither page nor endpoint. This should never happen');
					}
				}

				return response;
			}

			if (state.error && event.isSubRequest) {
				// avoid overwriting the headers. This could be a same origin fetch request
				// to an external service from the root layout while rendering an error page
				const headers = new Headers(request.headers);
				headers.set('x-sveltekit-error', 'true');
				return await fetch(request, { headers, redirect: 'manual' });
			}

			if (state.error) {
				return text('Internal Server Error', {
					status: 500
				});
			}

			// if this request came direct from the user, rather than
			// via our own `fetch`, render a 404 page
			if (state.depth === 0) {
				// Error-page data requests only invalidate the root layout.
				if (
					!state.prerendering &&
					is_data_request &&
					invalidated_data_nodes?.length === 1 &&
					invalidated_data_nodes[0]
				) {
					return await render_data(
						event,
						state,
						{ page: { layouts: [], leaf: 0 } },
						invalidated_data_nodes,
						// there is no route to take a trailing slash option from, and the
						// SSR'd error page sees the pathname as-is
						'ignore'
					);
				}

				if (non_html_fetch_destinations.has(event.request.headers.get('sec-fetch-dest') ?? '')) {
					return text('Not Found', {
						status: 404,
						headers: { vary: 'Sec-Fetch-Dest' }
					});
				}

				return await respond_with_error({
					event,
					state,
					error: new SvelteKitError(404, 'Not Found', `Not found: ${event.url.pathname}`),
					resolve_opts
				});
			}

			if (state.prerendering) {
				return text('not found', { status: 404 });
			}

			// we can't load the endpoint from our own manifest,
			// so we need to make an actual HTTP request
			const response = await fetch(request, { redirect: 'manual' });

			// clone the response so that headers are mutable (https://github.com/sveltejs/kit/issues/13857)
			return new Response(response.body, response);
		} catch (e) {
			// TODO if `e` is instead named `error`, some fucked up Vite transformation happens
			// and I don't even know how to describe it. need to investigate at some point

			// HttpError from endpoint can end up here - TODO should it be handled there instead?
			return await handle_fatal_error(event, state, e);
		} finally {
			event.cookies.set = () => {
				e.cookies_set_after_response();
			};

			// @ts-expect-error this has to be assigned lazily
			event.setHeaders = () => {
				e.set_headers_after_response();
			};
		}
	}
}

/**
 * @param {import('types').PageNodeIndexes} page
 */
export function load_page_nodes(page) {
	return Promise.all([
		// we use == here rather than === because [undefined] serializes as "[null]"
		...page.layouts.map((n) => (n == undefined ? n : manifest.nodes[n]())),
		manifest.nodes[page.leaf]()
	]);
}

/**
 * It's likely that, in a distributed system, there are spans starting outside the SvelteKit server -- eg.
 * started on the frontend client, or in a service that calls the SvelteKit server. There are standardized
 * ways to represent this context in HTTP headers, so we can extract that context and run our tracing inside of it
 * so that when our traces are exported, they are associated with the correct parent context.
 * @param {typeof internal_respond} fn
 * @returns {typeof internal_respond}
 */
function propagate_context(fn) {
	return async (req, ...rest) => {
		if (otel === null) {
			return fn(req, ...rest);
		}

		const { propagation, context } = await otel;
		const c = propagation.extract(context.active(), Object.fromEntries(req.headers));
		return context.with(c, async () => {
			return await fn(req, ...rest);
		});
	};
}

/**
 * @param {object} opts
 * @param {string} opts.request_url - The original request URL
 * @param {string} opts.resolved_path - The resolved pathname
 * @param {boolean} opts.is_data_request - Whether the request is a data request
 * @param {boolean} opts.is_route_resolution_request -
 * @returns {URL}
 */
function denormalise_url({
	request_url,
	resolved_path,
	is_data_request,
	is_route_resolution_request
}) {
	const url = new URL(request_url);
	url.pathname = is_data_request
		? add_data_suffix(resolved_path)
		: is_route_resolution_request
			? add_resolution_suffix(resolved_path)
			: resolved_path;
	return url;
}
