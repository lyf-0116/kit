/** @type {import('./$types').RequestHandler} */
export function GET() {
	return new Response('endpoint GET');
}

/** @type {import('./$types').RequestHandler} */
export function POST() {
	return new Response('endpoint POST');
}
