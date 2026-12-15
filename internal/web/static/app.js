// freshgo: keys, and actions that do not leave the page. Every page works
// without this script; it only makes links and forms quicker to use.
(() => {
	'use strict';

	// A page opened in place (htmx) comes with its own body: what the script
	// read off the page and did to it is read and done again.
	let config = {};
	let keys = {};
	let urls = {};
	const readConfig = () => {
		try {
			config = JSON.parse(document.body.dataset.config || '{}');
		} catch {
			// A page without settings has no keys of its own.
			config = {};
		}
		keys = config.keys || {};
		urls = config.urls || {};
	};
	readConfig();
	const t = (key) => (config.texts && config.texts[key]) || key;

	let entries = document.querySelector('.entries');
	let tree = document.getElementById('tree');
	let messages = document.getElementById('messages');

	const mounts = [];
	const onContent = (mount) => {
		mounts.push(mount);
		mount();
	};

	const el = (tag, attrs, ...children) => {
		const node = document.createElement(tag);
		for (const [name, value] of Object.entries(attrs || {})) {
			node.setAttribute(name, value);
		}
		node.append(...children);
		return node;
	};

	// say puts a message where screen readers announce it. It lies over the
	// page, so that nothing moves, and goes after a while; one that the
	// page shows otherwise is for screen readers alone.
	let lastSaid = null;
	const say = (text, shown = true) => {
		if (!messages) {
			return;
		}
		if (lastSaid) {
			lastSaid.remove();
		}
		const line = el('p', { class: shown ? 'said' : 'visually-hidden' }, text);
		lastSaid = line;
		messages.append(line);
		setTimeout(() => line.remove(), 5000);
	};

	const parse = (html) => new DOMParser().parseFromString(html, 'text/html');

	// ask fetches a page or a part of one as the reader in front of it.
	const ask = (url, options) => {
		if (options?.method && options.method !== 'GET') {
			forgetPrepared();
		}
		return fetch(url, { credentials: 'same-origin', ...options });
	};

	// Only one unread page is prepared, in memory and for this mounted page.
	// It is never shown without an authenticated conditional GET. Events are
	// only an early eviction hint; a missed event cannot make stale HTML valid.
	let prepared = null;
	let preparing = null;
	let prepareTimer = 0;
	function forgetPrepared() {
		clearTimeout(prepareTimer);
		preparing?.abort();
		preparing = prepared = null;
	}
	const prepareUnread = () => {
		forgetPrepared();
		if (!document.querySelector('.account-name') || !urls.unread || document.hidden || navigator.connection?.saveData) {
			return;
		}
		const url = new URL(urls.unread, location.href);
		if (url.origin !== location.origin || url.href === location.href || entries?.dataset.state === 'unread') {
			return;
		}
		prepareTimer = setTimeout(async () => {
			const controller = new AbortController();
			preparing = controller;
			const timeout = setTimeout(() => controller.abort(), 5000);
			try {
				const response = await ask(url.href, { headers: { 'X-Prepare': 'true' }, signal: controller.signal, redirect: 'error' });
				if (!response.ok || !response.headers.get('Content-Type')?.startsWith('text/html') || !response.headers.has('ETag') || !response.headers.has('X-Prepared-At')) {
					await response.body?.cancel();
					return;
				}
				// Bound both the retained HTML and a response being downloaded.
				const reader = response.body.getReader();
				const chunks = [];
				let size = 0;
				for (;;) {
					const { value, done } = await reader.read();
					if (done) {
						break;
					}
					size += value.byteLength;
					if (size > 2 * 1024 * 1024) {
						await reader.cancel();
						return;
					}
					chunks.push(value);
				}
				if (!controller.signal.aborted) {
					prepared = { url: url.href, body: new Blob(chunks), headers: response.headers, until: performance.now() + 15000 };
				}
			} catch {
				// Speculation is optional: navigation still uses its normal request.
			} finally {
				clearTimeout(timeout);
				if (preparing === controller) {
					preparing = null;
				}
			}
		}, 100);
	};
	window.addEventListener('pagehide', forgetPrepared);
	document.addEventListener('visibilitychange', () => {
		if (document.hidden) {
			forgetPrepared();
		}
	});

	// ---- The colour of the window ----

	// A phone and the window of the installed application take the colour
	// of the header for their own bars. It is read off the page, where the
	// look and the theme have set it, also when the system goes dark.
	const tint = el('meta', { name: 'theme-color' });
	const paint = () => {
		const header = document.querySelector('.site-header');
		if (header) {
			tint.setAttribute('content', getComputedStyle(header).backgroundColor);
		}
	};
	document.head.append(tint);
	window.matchMedia('(prefers-color-scheme: dark)').addEventListener('change', paint);
	onContent(paint);

	// ---- The menu ----

	// On a narrow screen the menu folds behind a button; without the script
	// the button stays hidden and the menu in sight.
	// So do the controls of a stream.
	const foldable = (selector) => {
		for (const fold of document.querySelectorAll(selector)) {
			fold.hidden = false;
			fold.addEventListener('click', () => {
				fold.setAttribute('aria-expanded', String(fold.getAttribute('aria-expanded') !== 'true'));
			});
		}
	};
	onContent(() => foldable('.menu-toggle, .filters-toggle'));

	// ---- Entries ----

	// current is the entry keys act on.
	let current = null;

	const listed = () => (entries ? Array.from(entries.querySelectorAll('article.entry')) : []);
	const detailsOf = (article) => article.querySelector('details');
	const isOpen = (article) => detailsOf(article).open;

	const setCurrent = (article) => {
		if (current && current !== article) {
			current.classList.remove('current');
		}
		current = article;
		if (article) {
			article.classList.add('current');
		}
	};

	// wasOpened makes an entry read when the reader opens it, if they want so.
	const wasOpened = (article) => {
		if (config.markOnOpen && isOpen(article)) {
			act(article, 'read', true);
		}
	};

	// Among rows one entry is open at a time, whoever opened the others, a
	// key or the reader by the row; where every entry is listed open, they
	// stay so.
	const unfold = (article) => {
		if (entries.dataset.view !== 'expanded') {
			for (const other of listed()) {
				if (other !== article && isOpen(other)) {
					detailsOf(other).open = false;
				}
			}
		}
		detailsOf(article).open = true;
	};

	const select = (article, open) => {
		if (open) {
			unfold(article);
		}
		setCurrent(article);
		article.focus({ preventScroll: true });
		article.scrollIntoView({ block: 'start' });
		if (open) {
			wasOpened(article);
		}
	};

	// move goes to the next or the previous entry, loading the next page
	// when the list ends.
	const move = async (step, open, unreadOnly) => {
		const pick = () => {
			const list = listed();
			let at = current ? list.indexOf(current) : -1;
			if (at < 0 && step < 0) {
				return null;
			}
			for (at += step; at >= 0 && at < list.length; at += step) {
				if (!unreadOnly || !list[at].classList.contains('read')) {
					return list[at];
				}
			}
			return null;
		};
		let target = pick();
		while (!target && step > 0 && (await loadMore())) {
			target = pick();
		}
		if (target) {
			select(target, open);
		} else if (entries) {
			say(t('js.no-entry'));
		}
	};

	const toggle = (article) => {
		detailsOf(article).open = !isOpen(article);
		setCurrent(article);
		wasOpened(article);
	};

	// asked is the form of an entry that asks for its translation.
	const asked = (article) => {
		const form = article.querySelector('form.entry-action[action$="/translate"]');
		return form && form.elements.do.value === 'translate' ? form : null;
	};

	// waiting has the button of a translation under way say that it waits,
	// and keeps beside it what the button offers. Every answer about the
	// entry brings new buttons, also the answer to another action.
	const waiting = (article) => {
		const button = asked(article) && asked(article).querySelector('button');
		if (!button || !article.dataset.waiting) {
			return;
		}
		if (!('offers' in button.dataset)) {
			button.dataset.offers = button.textContent;
		}
		button.textContent = article.dataset.waiting;
		button.setAttribute('aria-busy', 'true');
	};

	// sync brings an entry of the page up to date with what the server
	// says it is now, without touching the text being read, unless it is
	// the text that was asked for.
	const sync = (article, fresh, text) => {
		const focused = article.contains(document.activeElement) ? document.activeElement : null;
		const form = focused && focused.closest('form.entry-action');
		const action = form && form.getAttribute('action');
		// The controls among the actions that belong to no form are told
		// by what they are.
		const kinds = ['.entry-actions > a.original', '.entry-actions > a.entry-page', 'details.share > summary', 'button[data-fold]'];
		const kind = focused && kinds.find((selector) => focused.matches(selector));
		article.classList.toggle('read', fresh.classList.contains('read'));
		// The menu of sharing is among the actions that are replaced: it
		// stays open if it was.
		const menu = article.querySelector('details.share');
		const shared = Boolean(menu && menu.open);
		const ways = 'a, button:not([hidden])';
		const way = menu && menu.contains(focused) ? Array.from(menu.querySelectorAll(ways)).indexOf(focused) : -1;
		const parts = ['.entry-state', '.entry-star', '.entry-labels', '.entry-suggestions', '.entry-actions'];
		for (const part of text ? [...parts, '.entry-title', '.entry-excerpt', '.entry-summary', '.entry-content'] : parts) {
			const old = article.querySelector(part);
			const now = fresh.querySelector(part);
			if (old && now) {
				old.replaceWith(now);
			} else if (old) {
				old.remove();
			} else if (now && part === '.entry-excerpt') {
				// The row has it after the title, or after the disclosure action
				// when the title links to the original site.
				(article.querySelector('.entry-open-here') || article.querySelector('.entry-title')).after(now);
			} else if (now && part === '.entry-summary') {
				// It stands between the line of the entry and its text.
				article.querySelector('.entry-meta').after(now);
			} else if (now) {
				(article.querySelector('.entry-body') || article).append(now);
			}
		}
		waiting(article);
		revealShares(article);
		const fresher = article.querySelector('details.share');
		if (shared && fresher) {
			fresher.open = true;
		}
		if (way >= 0 && fresher) {
			(fresher.querySelectorAll(ways)[way] || fresher.querySelector('summary')).focus({ preventScroll: true });
		} else if (action) {
			// The button that was pressed is gone; its successor takes the focus.
			const button = article.querySelector(`form.entry-action[action="${CSS.escape(action)}"] button`);
			(button || article).focus({ preventScroll: true });
		} else if (kind) {
			(article.querySelector(kind) || article).focus({ preventScroll: true });
		} else if (focused && !article.contains(document.activeElement)) {
			article.focus({ preventScroll: true });
		}
	};

	// Actions on entries go one after the other: each answer says what the
	// entry is like, and the last one asked for has to be the last one shown.
	let queue = Promise.resolve();
	const inTurn = (work) => {
		const turn = queue.then(work);
		queue = turn.catch(() => {});
		return turn;
	};

	// tell says what an action on an entry has to say: to screen readers,
	// and in the entry beside its actions, where the reader pressed and
	// looks. The next action on the entry takes it away.
	const tell = (article, text) => {
		say(text);
		const actions = article.querySelector('.entry-actions');
		if (actions) {
			for (const old of actions.querySelectorAll('.entry-notice')) {
				old.remove();
			}
			actions.append(el('p', { class: 'entry-notice' }, text));
		}
	};

	// post submits a form about an entry and puts the answer in place.
	// Meanwhile the button of the form shows that it waits.
	const post = async (form, article) => {
		const button = form.closest('.entry-actions') && form.querySelector('button');
		if (button) {
			button.setAttribute('aria-busy', 'true');
		}
		const failed = () => {
			if (button) {
				button.removeAttribute('aria-busy');
			}
			tell(article, t('js.failed'));
			return false;
		};
		let response;
		try {
			response = await ask(form.action, {
				method: 'POST',
				body: new URLSearchParams(new FormData(form)),
				headers: { 'X-Fragment': 'entry' },
			});
		} catch {
			return failed();
		}
		const fresh = response.ok ? parse(await response.text()).querySelector('article.entry') : null;
		if (!fresh) {
			return failed();
		}
		sync(article, fresh, /\/(fulltext|translate|summary)$/.test(form.getAttribute('action')));
		const notice = response.headers.get('X-Notice');
		if (notice) {
			tell(article, decodeURIComponent(notice));
		}
		refreshTree();
		return response.headers.get('X-Progress') || true;
	};

	// send submits a form about an entry when its turn comes. A form of the
	// entry that an answer has replaced meanwhile gives way to its successor.
	const send = (form, article) => inTurn(() => {
		const action = CSS.escape(form.getAttribute('action'));
		const live = form.isConnected ? form : article.querySelector(`form.entry-action[action="${action}"]`);
		return live ? post(live, article) : false;
	});

	// translate has an entry translated a few paragraphs at a time, each
	// part shown as it comes, until none is left or the reader presses the
	// button again, which then says so.
	const translate = async (article) => {
		// The button says at once what was asked of it: the answer of a
		// model takes seconds.
		const wait = (text) => {
			article.dataset.waiting = text;
			waiting(article);
		};
		if (article.dataset.translating) {
			delete article.dataset.translating;
			wait(t('js.translate-stopping'));
			return;
		}
		article.dataset.translating = '1';
		wait(`${t('js.translating')}…`);
		say(t('js.translate-begun'), false);
		while (article.dataset.translating && asked(article)) {
			const progress = await inTurn(() => (asked(article) ? post(asked(article), article) : false));
			const [done, total] = typeof progress === 'string' ? progress.split('/').map(Number) : [0, 0];
			if (!(done < total) || !asked(article)) {
				break;
			}
			if (article.dataset.translating) {
				wait(`${t('js.translating')} (${Math.floor(done * 100 / total)}%)`);
			}
		}
		delete article.dataset.translating;
		delete article.dataset.waiting;
		// A button still waiting says again what it offers.
		const button = asked(article) && asked(article).querySelector('button');
		if (button && 'offers' in button.dataset) {
			button.textContent = button.dataset.offers;
			delete button.dataset.offers;
			button.removeAttribute('aria-busy');
		}
	};

	// submit sends a form about an entry: the one that translates goes on
	// by itself, any other is sent once.
	const submit = (form, article) => {
		if (form.getAttribute('action').endsWith('/translate') && form.elements.do.value === 'translate') {
			return translate(article);
		}
		return send(form, article);
	};

	// act presses the button of an entry that marks it read or stars it.
	// With unreadOnly it leaves an entry alone that is read by the time its
	// turn comes: the button would make it unread again.
	const act = (article, kind, unreadOnly) => inTurn(() => {
		const form = article.querySelector(`form.entry-action[action$="/${kind}"]`);
		if (!form || (unreadOnly && article.classList.contains('read'))) {
			return false;
		}
		return post(form, article);
	});

	onContent(() => {
		if (!entries) {
			return;
		}
		entries.addEventListener('submit', (event) => {
			const article = event.target.closest('article.entry');
			if (article && event.target.matches('form.entry-action')) {
				event.preventDefault();
				submit(event.target, article);
			}
		});
		entries.addEventListener('focusin', (event) => {
			const article = event.target.closest('article.entry');
			if (article) {
				setCurrent(article);
			}
		});
		entries.addEventListener('click', (event) => {
			const summary = event.target.closest('summary');
			const article = summary && summary.closest('article.entry');
			if (article && !isOpen(article)) {
				// The row opens its entry the way a key does, and the title
				// comes to the top: the entries closed above it took the
				// place it had. The focus stays where the reader put it.
				event.preventDefault();
				unfold(article);
				setCurrent(article);
				article.scrollIntoView({ block: 'start' });
				wasOpened(article);
			} else if (article) {
				setCurrent(article);
			}
		});
		const named = location.hash.startsWith('#e') && document.getElementById(location.hash.slice(1));
		if (named && named.matches('article.entry')) {
			setCurrent(named);
			named.focus({ preventScroll: true });
		}
	});

	// ---- Sorting ----

	// The order applies as it is chosen; the button is for a page without
	// the script.
	onContent(() => {
		const sorting = document.querySelector('form.sorting');
		if (sorting) {
			sorting.querySelector('button').hidden = true;
			sorting.addEventListener('change', () => sorting.requestSubmit());
		}
	});

	// ---- Sharing ----

	// What a browser does itself to pass an entry on needs the script: the
	// buttons for it are hidden without one.
	const shareWith = {
		clipboard: (link) => navigator.clipboard.writeText(link).then(() => say(t('js.copied')), () => say(t('js.failed'))),
		print: () => window.print(),
		'web-sharing-api': (link, title) => navigator.share({ url: link, title }).catch(() => {}),
	};
	const canShare = {
		clipboard: () => Boolean(navigator.clipboard),
		print: () => true,
		'web-sharing-api': () => Boolean(navigator.share),
	};

	function revealShares(root) {
		for (const button of root.querySelectorAll('button[data-share]')) {
			const kind = button.dataset.share;
			button.hidden = !(canShare[kind] && canShare[kind]());
		}
		// Folding an entry by its button needs the script as well.
		for (const button of root.querySelectorAll('button[data-fold]')) {
			button.hidden = false;
		}
	}
	onContent(() => {
		revealShares(document);
		for (const bar of document.querySelectorAll('.reader-bar')) {
			bar.hidden = false;
		}
	});

	document.addEventListener('click', (event) => {
		const button = event.target.closest('button[data-share]');
		if (button && shareWith[button.dataset.share]) {
			shareWith[button.dataset.share](button.dataset.link, button.dataset.title);
		}
		// A button that does what a key does.
		const ran = event.target.closest('button[data-run]');
		if (ran) {
			run(ran.dataset.run);
		}
		const fold = event.target.closest('button[data-fold]');
		const folded = fold && fold.closest('article.entry');
		if (folded) {
			// The button goes with the text: the focus moves to the title,
			// which is brought back into the window.
			folded.querySelector('details').open = false;
			folded.querySelector('summary').focus();
			folded.scrollIntoView({ block: 'nearest' });
		}
	});

	// save has the server keep an entry in the first service of its menu
	// that the server saves to itself.
	const save = (article) => {
		const form = article.querySelector('details.share form.entry-action[action$="/save"]');
		if (!form) {
			say(t('js.no-linkding'));
			return;
		}
		send(form, article);
	};

	// share opens the ways an entry can be sent on, or goes the only way
	// there is.
	const share = (article) => {
		const menu = article.querySelector('details.share');
		if (!menu) {
			say(t('js.no-share'));
			return;
		}
		const ways = Array.from(menu.querySelectorAll('a, button:not([hidden])'));
		if (ways.length === 1) {
			ways[0].click();
			return;
		}
		// The menu is in the text of the entry, which may be folded.
		detailsOf(article).open = true;
		menu.open = true;
		if (ways.length) {
			ways[0].focus();
		}
	};

	// ---- Settings ----

	// Reveal invalid controls before the browser tries to focus them.
	document.addEventListener('invalid', (event) => {
		const group = event.target.closest('details.setting-group');
		if (group) {
			group.open = true;
		}
	}, true);

	// ---- Notifications ----

	// The button of the profile asks the browser for permission and
	// subscribes it to the push service; the service worker is registered
	// only then, when the reader asks for notifications.
	onContent(() => {
		const pushToggle = document.getElementById('push-toggle');
		if (!pushToggle || !urls.push || !('serviceWorker' in navigator && 'PushManager' in window && 'Notification' in window)) {
			return;
		}
		document.getElementById('push').hidden = false;

		// The key of the server is base64url; the browser wants its bytes.
		const keyBytes = (text) => {
			const padded = text.replace(/-/g, '+').replace(/_/g, '/').padEnd(Math.ceil(text.length / 4) * 4, '=');
			return Uint8Array.from(atob(padded), (c) => c.charCodeAt(0));
		};
		const post = (url, body) => ask(url, {
			method: 'POST',
			headers: { 'Content-Type': 'application/json' },
			body: JSON.stringify(body),
		}).then((response) => {
			if (!response.ok) {
				throw new Error(`HTTP ${response.status}`);
			}
		});
		const show = (on) => {
			pushToggle.setAttribute('aria-pressed', String(on));
			pushToggle.textContent = on ? t('js.push.disable') : t('js.push.enable');
		};
		// The subscription of this browser, if it has one; it does not
		// register the worker.
		const current = async () => {
			const registration = await navigator.serviceWorker.getRegistration(urls.worker);
			return registration ? registration.pushManager.getSubscription() : null;
		};
		current().then((subscription) => show(Boolean(subscription)), () => {});

		const enable = async () => {
			if ((await Notification.requestPermission()) !== 'granted') {
				say(t('js.push.denied'));
				return;
			}
			await navigator.serviceWorker.register(urls.worker);
			const registration = await navigator.serviceWorker.ready;
			const subscription = await registration.pushManager.subscribe({
				userVisibleOnly: true,
				applicationServerKey: keyBytes(pushToggle.dataset.key),
			});
			try {
				await post(urls.push, subscription.toJSON());
			} catch (error) {
				// A browser the server does not know would be told of nothing.
				await subscription.unsubscribe();
				throw error;
			}
			show(true);
		};
		const disable = async () => {
			const subscription = await current();
			if (subscription) {
				await post(urls.pushDelete, { endpoint: subscription.endpoint });
				await subscription.unsubscribe();
			}
			show(false);
		};
		pushToggle.addEventListener('click', async () => {
			pushToggle.disabled = true;
			try {
				await (pushToggle.getAttribute('aria-pressed') === 'true' ? disable() : enable());
			} catch {
				say(t('js.failed'));
			} finally {
				pushToggle.disabled = false;
			}
		});
	});

	// ---- Passkeys ----

	// An authenticator speaks bytes and the server base64url.
	const fromBase64url = (text) => {
		const padded = text.replace(/-/g, '+').replace(/_/g, '/').padEnd(Math.ceil(text.length / 4) * 4, '=');
		return Uint8Array.from(atob(padded), (c) => c.charCodeAt(0));
	};
	const toBase64url = (buffer) => btoa(String.fromCharCode(...new Uint8Array(buffer)))
		.replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
	const descriptors = (list) => (list || []).map((item) => ({ ...item, id: fromBase64url(item.id) }));
	const postJSON = (url, body) => ask(url, {
		method: 'POST',
		headers: { 'Content-Type': 'application/json' },
		body: JSON.stringify(body),
	});

	// ceremony asks the server for the options of a ceremony, has the
	// authenticator answer them and hands the answer back to the server;
	// it returns the answer of the server. The server asks for a recent login
	// before it adds a passkey: the reader is sent to give one.
	const ceremony = async (begin, body, finish, use) => {
		const began = await postJSON(begin, body);
		if (began.status === 403) {
			const refusal = await began.json().catch(() => ({}));
			if (refusal.reauth) {
				window.location.assign(refusal.reauth);
				return null;
			}
		}
		if (!began.ok) {
			throw new Error(`HTTP ${began.status}`);
		}
		const finished = await postJSON(finish, await use((await began.json()).publicKey));
		if (!finished.ok) {
			throw new Error(`HTTP ${finished.status}`);
		}
		return finished;
	};

	const registration = async (options) => {
		const credential = await navigator.credentials.create({
			publicKey: {
				...options,
				challenge: fromBase64url(options.challenge),
				user: { ...options.user, id: fromBase64url(options.user.id) },
				excludeCredentials: descriptors(options.excludeCredentials),
			},
		});
		return {
			id: credential.id,
			rawId: toBase64url(credential.rawId),
			type: credential.type,
			authenticatorAttachment: credential.authenticatorAttachment || undefined,
			response: {
				clientDataJSON: toBase64url(credential.response.clientDataJSON),
				attestationObject: toBase64url(credential.response.attestationObject),
				transports: credential.response.getTransports ? credential.response.getTransports() : [],
			},
			clientExtensionResults: credential.getClientExtensionResults(),
		};
	};

	const assertion = async (options) => {
		const credential = await navigator.credentials.get({
			publicKey: { ...options, challenge: fromBase64url(options.challenge), allowCredentials: descriptors(options.allowCredentials) },
		});
		const { response } = credential;
		return {
			id: credential.id,
			rawId: toBase64url(credential.rawId),
			type: credential.type,
			authenticatorAttachment: credential.authenticatorAttachment || undefined,
			response: {
				clientDataJSON: toBase64url(response.clientDataJSON),
				authenticatorData: toBase64url(response.authenticatorData),
				signature: toBase64url(response.signature),
				userHandle: response.userHandle ? toBase64url(response.userHandle) : undefined,
			},
			clientExtensionResults: credential.getClientExtensionResults(),
		};
	};

	// attempt runs a ceremony behind a button: the button waits meanwhile,
	// and the line that says it failed is shown when it does.
	const attempt = async (button, run) => {
		const failed = document.getElementById('passkey-failed');
		failed.hidden = true;
		button.disabled = true;
		button.setAttribute('aria-busy', 'true');
		try {
			await run();
		} catch {
			failed.hidden = false;
		} finally {
			button.disabled = false;
			button.removeAttribute('aria-busy');
		}
	};

	// The profile adds a passkey and the login page logs in with one; what
	// offers either is hidden until the browser is found to have passkeys.
	onContent(() => {
		if (!window.PublicKeyCredential || !navigator.credentials) {
			return;
		}
		const add = document.getElementById('passkey-add');
		if (add) {
			document.getElementById('passkey-needs-browser').hidden = true;
			add.hidden = false;
			const button = document.getElementById('passkey-register');
			button.addEventListener('click', () => attempt(button, async () => {
				const finished = await ceremony(add.dataset.begin, { name: document.getElementById('passkey-new').value },
					add.dataset.finish, registration);
				if (finished) {
					window.location.reload();
				}
			}));
		}
		const signIn = document.getElementById('passkey-signin');
		if (signIn) {
			signIn.hidden = false;
			const needs = document.getElementById('passkey-signin-needs-browser');
			if (needs) {
				needs.hidden = true;
			}
			const button = signIn.querySelector('button');
			button.addEventListener('click', () => attempt(button, async () => {
				const remember = document.getElementById('remember');
				const finished = await ceremony(signIn.dataset.begin,
					{ next: signIn.dataset.next, remember: Boolean(remember && remember.checked) }, signIn.dataset.finish, assertion);
				if (finished) {
					window.location.assign((await finished.json()).next);
				}
			}));
		}
	});

	// ---- The next page ----

	let loading = null;

	// loadMore appends the next page to the list; false when there is none.
	const loadMore = () => {
		const link = document.querySelector('.more a[rel="next"]');
		if (!entries || !link) {
			return Promise.resolve(false);
		}
		if (!loading) {
			const list = entries;
			list.setAttribute('aria-busy', 'true');
			loading = ask(link.href)
				.then((response) => (response.ok ? response.text() : Promise.reject(new Error(response.status))))
				.then((html) => {
					// The page of a stream the reader has left goes nowhere.
					if (!list.isConnected) {
						return false;
					}
					const page = parse(html);
					const batch = document.createDocumentFragment();
					const seen = new Set(Array.from(list.children, (article) => article.id));
					for (const article of page.querySelectorAll('.entries > article.entry')) {
						if (!seen.has(article.id)) {
							seen.add(article.id);
							batch.append(document.adoptNode(article));
						}
					}
					revealShares(batch);
					list.append(batch);
					const more = page.querySelector('.more');
					const old = document.querySelector('.more');
					if (more) {
						old.replaceWith(document.adoptNode(more));
						watchEnd();
					} else {
						old.remove();
					}
					return true;
				})
				.catch(() => {
					say(t('js.failed'));
					return false;
				})
				.finally(() => {
					list.removeAttribute('aria-busy');
					loading = null;
				});
		}
		return loading;
	};

	const nearEnd = 'IntersectionObserver' in window && new IntersectionObserver((seen) => {
		if (seen.some((one) => one.isIntersecting)) {
			loadMore();
		}
	}, { rootMargin: '600px' });

	function watchEnd() {
		const more = document.querySelector('.more');
		if (config.autoLoad && nearEnd && more) {
			nearEnd.disconnect();
			nearEnd.observe(more);
		}
	}
	onContent(watchEnd);

	// ---- The tree ----

	let treeTimer = 0;
	// newEntries is set when the server told of entries that came: the
	// fresh tree then says how many the stream being read got.
	let newEntries = false;
	// told is set when the change came from elsewhere, not from an action
	// of the reader on this page.
	let told = false;
	// treeAsked counts the times the tree was asked for: an answer that a
	// later question overtook may be older than what an action showed.
	let treeAsked = 0;
	// offer is the message that offers to list the unread entries.
	let offer = null;

	// maxShown is how many listed entries the tree is asked for with, as
	// the server answers at most.
	const maxShown = 300;

	// shownIDs names the entries the page lists, those around the current
	// one when there are too many.
	const shownIDs = () => {
		const rows = entries ? Array.from(entries.querySelectorAll(':scope > article.entry')) : [];
		const at = Math.max(0, rows.indexOf(current));
		const from = Math.max(0, Math.min(at - maxShown / 2, rows.length - maxShown));
		return rows.slice(from, from + maxShown).map((article) => article.id.slice(1)).join(',');
	};

	// The parts of an entry that tell what state it is in.
	const stateParts = ['.entry-state', '.entry-star', '.entry-labels'];
	const changed = (article, fresh) => article.classList.contains('read') !== fresh.classList.contains('read')
		|| stateParts.some((part) => {
			const old = article.querySelector(part);
			const now = fresh.querySelector(part);
			return (old && old.outerHTML) !== (now && now.outerHTML);
		});

	// reload lists the stream again in place.
	const reload = () => {
		if (window.htmx) {
			htmx.ajax('GET', location.href, { target: document.body, swap: 'outerSync' });
		} else {
			location.reload();
		}
	};

	// offerUnread says that unread entries came and offers to list them;
	// the offer stays until it is taken or the page is left.
	const offerUnread = () => {
		if (!messages || (offer && offer.isConnected)) {
			return;
		}
		const button = el('button', { type: 'button' }, t('js.show-unread'));
		button.addEventListener('click', reload);
		offer = el('p', { class: 'said offer' }, t('js.unread-came'), ' ', button);
		messages.append(offer);
	};

	// listChanged brings the entries the page lists up to the state the
	// server says they are in. An adaptive stream that listed all entries
	// for want of unread ones lists the unread ones when some came from
	// elsewhere: at once while no entry is open, by the offer otherwise.
	const listChanged = (answer, elsewhere) => {
		const fresh = answer.querySelector('.entries');
		if (!entries || !fresh) {
			return;
		}
		for (const article of fresh.querySelectorAll(':scope > article.entry')) {
			const shown = document.getElementById(article.id);
			if (shown && entries.contains(shown) && changed(shown, article)) {
				sync(shown, document.adoptNode(article), false);
			}
		}
		if (elsewhere && 'adaptive' in entries.dataset && entries.dataset.state === 'all' && fresh.dataset.state === 'unread') {
			if (entries.querySelector(':scope > article.entry > details[open]')) {
				offerUnread();
			} else {
				reload();
			}
		}
	};

	// refreshTree brings the counts of the tree and the state of the listed
	// entries up to date; elsewhere says that the change came from elsewhere.
	function refreshTree(elsewhere = false) {
		forgetPrepared();
		if (!tree) {
			return;
		}
		told ||= elsewhere;
		const asked = ++treeAsked;
		clearTimeout(treeTimer);
		treeTimer = setTimeout(async () => {
			const announce = newEntries;
			const fromElsewhere = told;
			newEntries = told = false;
			// A later question takes over what this one was to tell.
			const overtaken = () => {
				newEntries ||= announce;
				told ||= fromElsewhere;
			};
			const here = location.href;
			let response;
			try {
				response = await ask(here, { headers: { 'X-Fragment': 'tree', 'X-Entries': shownIDs() } });
			} catch {
				return;
			}
			if (asked !== treeAsked) {
				overtaken();
				return;
			}
			// The tree of a stream the reader has left is not the one shown.
			const answer = response.ok && location.href === here ? parse(await response.text()) : null;
			if (asked !== treeAsked) {
				overtaken();
				return;
			}
			const fresh = answer && answer.querySelector('details');
			const old = tree.querySelector('details');
			if (!fresh || !old) {
				return;
			}
			listChanged(answer, fromElsewhere);
			const count = document.getElementById('stream-unread');
			const counted = answer.getElementById('stream-unread');
			if (count && counted) {
				const more = Number(counted.textContent) - Number(count.textContent);
				count.replaceWith(document.adoptNode(counted));
				if (announce && more > 0) {
					say(t('js.new-entries').replace('%d', more));
				}
			}
			const focused = tree.contains(document.activeElement) ? document.activeElement.getAttribute('href') : null;
			fresh.open = old.open;
			old.replaceWith(document.adoptNode(fresh));
			foldBranches();
			if (focused) {
				const link = Array.from(tree.querySelectorAll('a')).find((a) => a.getAttribute('href') === focused);
				(link || tree.querySelector('summary')).focus({ preventScroll: true });
			}
		}, 200);
	}

	// The categories the reader folded stay folded on this browser.
	const foldedKey = 'freshgo.folded';
	const foldedBranches = () => {
		try {
			return new Set(JSON.parse(localStorage.getItem(foldedKey)) || []);
		} catch {
			return new Set();
		}
	};
	function foldBranches() {
		const folded = foldedBranches();
		for (const one of tree.querySelectorAll('details.branch')) {
			// The category being read, or the one of the feed being read,
			// shows where the reader is.
			one.open = !folded.has(one.dataset.branch) || Boolean(one.querySelector('ul a[aria-current="page"]'));
		}
	}

	onContent(() => {
		if (!tree) {
			return;
		}
		foldBranches();
		// What the reader folds and unfolds is kept; a category the script
		// opens, to show where the reader is, or a fresh tree brings open,
		// is not: the toggle event tells the two apart no more than the
		// attribute does, the click on the marker does.
		tree.addEventListener('click', (event) => {
			const marker = event.target.closest('details.branch > summary');
			if (!marker) {
				return;
			}
			// The category folds after this event, which is when the reader
			// may already be on the way to another page: what it will be is
			// kept now.
			const one = marker.parentElement;
			const folded = foldedBranches();
			if (one.open) {
				folded.add(one.dataset.branch);
			} else {
				folded.delete(one.dataset.branch);
			}
			try {
				localStorage.setItem(foldedKey, JSON.stringify(Array.from(folded)));
			} catch {
				// Without storage a fold lasts as long as the page.
			}
		});
	});

	// The tree unfolds over the stream: a click beside it folds it back.
	document.addEventListener('click', (event) => {
		const fold = tree && tree.querySelector('details');
		if (fold && fold.open && !tree.contains(event.target)) {
			fold.open = false;
		}
	});

	// ---- What the server tells ----

	// The page of a user who logged in hears from the server when the
	// counts change or entries come. The stream outlives the pages opened
	// in place; the browser opens it again when it breaks.
	let source = null;
	let sourceURL = '';
	// replaced is set when the server gave the place of the stream to newer
	// pages: one opened again would take the place of another.
	let replaced = false;
	const listening = () => source !== null && source.readyState === EventSource.OPEN;
	onContent(() => {
		const url = urls.events || '';
		// A stream the server turned down, as when the login it was
		// opened under ended, is not opened again by the browser.
		if (source && (url !== sourceURL || source.readyState === EventSource.CLOSED)) {
			source.close();
			source = null;
		}
		if (source || !url || replaced || !('EventSource' in window)) {
			return;
		}
		sourceURL = url;
		source = new EventSource(url);
		let lost = false;
		source.addEventListener('error', () => {
			lost = true;
		});
		// What changed while the stream was down was not told.
		source.addEventListener('open', () => {
			if (lost) {
				lost = false;
				refreshTree(true);
			}
		});
		source.addEventListener('tree', () => refreshTree(true));
		source.addEventListener('entries', () => {
			newEntries = true;
			refreshTree(true);
		});
		source.addEventListener('replaced', () => {
			replaced = true;
			source.close();
			source = null;
		});
	});
	// Without the stream the page looks for changes now and then.
	setInterval(() => {
		if (!document.hidden && !listening()) {
			refreshTree(true);
		}
	}, 120000);

	// goNode opens the next or the previous stream of the tree.
	const goNode = (step, unreadOnly) => {
		if (!tree) {
			return;
		}
		// The feeds of a folded category are passed over.
		const links = Array.from(tree.querySelectorAll('li a'))
			.filter((a) => !a.closest('details.branch:not([open]) > ul'));
		let at = links.findIndex((a) => a.getAttribute('aria-current') === 'page');
		for (at += step; at >= 0 && at < links.length; at += step) {
			if (!unreadOnly || links[at].parentElement.querySelector(':scope > .count')) {
				// The link opens the stream in place, as a click on it does.
				links[at].click();
				return;
			}
		}
	};

	// ---- Pages in place ----

	// Links and forms of the interface bring the next page in place of this
	// one (htmx, by the attributes of the body): its body, and the language
	// and colours of its root. The content is busy while it comes. Back and
	// forward ask for the page again and come back to where it was scrolled.
	const inPlace = (event) => event.detail.ctx && event.detail.ctx.target === document.body;
	const restored = (ctx) => Boolean(ctx.request.headers['HX-History-Restore-Request']);
	const busy = (on) => {
		const content = document.getElementById('content');
		if (content) {
			content.toggleAttribute('aria-busy', on);
		}
	};

	// go opens a page of the interface the way a link of it does.
	const go = (url) => {
		if (window.htmx) {
			htmx.ajax('GET', url, { target: document.body, swap: 'outerSync', push: 'true' });
		} else {
			location.href = url;
		}
	};

	// The forms of an entry in a stream are the script's own (U37).
	document.addEventListener('htmx:config:request', (event) => {
		const form = event.detail.ctx.request.form;
		if (form && form.matches('.entries form.entry-action')) {
			event.preventDefault();
		}
	});
	document.addEventListener('htmx:before:request', (event) => {
		if (inPlace(event)) {
			const cached = prepared;
			forgetPrepared();
			const { ctx } = event.detail;
			if (ctx.request.method === 'GET' && !restored(ctx) && cached && cached.until > performance.now()
				&& new URL(ctx.request.action, location.href).href === cached.url) {
				const fetchPage = ctx.fetch;
				ctx.fetch = async (url, options) => {
					const headers = new Headers(options.headers);
					headers.set('If-None-Match', cached.headers.get('ETag'));
					headers.set('X-Prepared-At', cached.headers.get('X-Prepared-At'));
					const response = await fetchPage(url, { ...options, headers });
					return response.status === 304 ? new Response(cached.body, { headers: cached.headers }) : response;
				};
			}
			busy(true);
		}
	});
	// A page that cannot be had in place, as one that sends the browser to
	// another site, is opened as without the script.
	document.addEventListener('htmx:error', (event) => {
		const { ctx, error } = event.detail;
		if (!ctx || ctx.target !== document.body || (error && error.name === 'AbortError')) {
			return;
		}
		if (ctx.request.method === 'GET') {
			location.href = ctx.request.action;
		} else {
			// A form is not sent twice; the reader is told it went nowhere.
			say(t('js.failed'));
		}
	});
	// What is not a page of the interface (a file, a feed) is not put in
	// place of one: a link to it is followed as without the script.
	document.addEventListener('htmx:before:response', (event) => {
		const { ctx } = event.detail;
		const kind = ctx.response.headers.get('Content-Type') || '';
		if (inPlace(event) && (!kind.startsWith('text/html') || ctx.response.headers.has('Content-Disposition'))) {
			event.preventDefault();
			busy(false);
			if (ctx.request.method === 'GET') {
				location.href = ctx.response.raw.url;
			}
		}
	});
	// The place in the page being left is kept with it in the history.
	document.addEventListener('htmx:before:history:update', () => {
		history.replaceState({ ...history.state, scrolled: window.scrollY }, '');
	});
	document.addEventListener('htmx:before:swap', (event) => {
		if (!inPlace(event)) {
			return;
		}
		const root = parse(event.detail.ctx.text.slice(0, event.detail.ctx.text.indexOf('<head'))).documentElement;
		for (const name of ['lang', 'data-theme', 'data-look', 'data-width']) {
			if (root.hasAttribute(name)) {
				document.documentElement.setAttribute(name, root.getAttribute(name));
			} else {
				document.documentElement.removeAttribute(name);
			}
		}
	});
	document.addEventListener('htmx:after:swap', (event) => {
		if (!inPlace(event)) {
			return;
		}
		readConfig();
		entries = document.querySelector('.entries');
		tree = document.getElementById('tree');
		messages = document.getElementById('messages');
		lastSaid = null;
		current = null;
		places = null;
		for (const mount of mounts) {
			mount();
		}
		const content = document.getElementById('content');
		// A page that comes is where a loaded one would be, at once.
		const top = restored(event.detail.ctx) && history.state ? history.state.scrolled || 0 : 0;
		window.scrollTo({ top, behavior: 'instant' });
		if (top > 0) {
			// The mounts above change the layout of the toolbar, and in the
			// first frame after the swap the page has been seen to move by a
			// couple of pixels from the place just set. The place is taken
			// again once that frame is laid out.
			requestAnimationFrame(() => requestAnimationFrame(() => window.scrollTo({ top, behavior: 'instant' })));
		}
		if (content && !document.querySelector('[autofocus]')) {
			content.focus({ preventScroll: true });
		}
	});
	document.addEventListener('htmx:finally:request', (event) => {
		if (inPlace(event)) {
			busy(false);
		}
	});

	onContent(prepareUnread);

	// ---- Dialogs ----

	let dialogs = 0;

	// dialog shows a modal dialog; the browser keeps the focus inside it and
	// Escape closes it, and the focus goes back to where it was.
	const dialog = (title, ...content) => {
		const id = `dialog-${++dialogs}`;
		const before = document.activeElement;
		const close = el('button', { type: 'button', class: 'link dialog-close' }, t('js.close'));
		const box = el('dialog', { class: 'dialog', 'aria-labelledby': id },
			el('header', null, el('h2', { id }, title), close), ...content);
		close.addEventListener('click', () => box.close());
		box.addEventListener('close', () => {
			box.remove();
			if (before && before.isConnected) {
				before.focus({ preventScroll: true });
			}
		});
		document.body.append(box);
		box.showModal();
		return box;
	};

	const showHelp = () => {
		const row = (key, name) => el('tr', null, el('td', null, key), el('th', { scope: 'row' }, name));
		const body = el('tbody', null,
			row(el('kbd', null, 'Enter'), t('js.help.fixed-enter')),
			row(el('kbd', null, 'Escape'), t('js.help.fixed-escape')),
			row(el('kbd', null, 'Ctrl+k'), t('js.help.fixed-palette')));
		for (const action of config.actions || []) {
			const works = action.key && allowed(action.key);
			body.append(row(works ? el('kbd', null, action.key) : t('js.help.none'), action.name));
		}
		const table = el('table', null,
			el('thead', null, el('tr', null,
				el('th', { scope: 'col' }, t('js.help.key')), el('th', { scope: 'col' }, t('js.help.action')))),
			body);
		const box = dialog(t('js.help'), el('div', { class: 'dialog-body', tabindex: '0' }, table));
		box.querySelector('.dialog-body').focus();
	};

	const confirmMarkAll = () => {
		const form = document.querySelector('.menu form[action$="/read-all"]');
		if (!form) {
			return;
		}
		const yes = el('button', { type: 'button' }, t('js.confirm'));
		const no = el('button', { type: 'button', class: 'link' }, t('js.cancel'));
		const box = dialog(t('js.confirm'), el('p', null, t('js.mark-all')), el('p', { class: 'dialog-buttons' }, yes, no));
		no.addEventListener('click', () => box.close());
		yes.addEventListener('click', () => {
			box.close();
			form.requestSubmit(form.querySelector('button[name="older"][value=""]'));
		});
		yes.focus();
	};

	// showLabels offers the labels of an entry in a dialog: the form of the
	// page of the entry, sent from here.
	const showLabels = async (article) => {
		const page = article.querySelector('.entry-actions a.entry-page');
		let form = null;
		try {
			const response = await ask(page.href);
			form = response.ok ? parse(await response.text()).querySelector('form#labels') : null;
		} catch {
			// Said below.
		}
		if (!form) {
			say(t('js.failed'));
			return;
		}
		form = document.adoptNode(form);
		form.action = new URL(form.getAttribute('action'), page.href).href;
		const here = article.querySelector('.entry-actions input[name="next"]');
		if (here) {
			form.querySelector('input[name="next"]').value = here.value;
		}
		const box = dialog(t('js.labels'), form);
		form.addEventListener('submit', async (event) => {
			event.preventDefault();
			if (await send(form, article)) {
				box.close();
			}
		});
		(form.querySelector('input[type="checkbox"], input[type="text"]') || form).focus();
	};

	// ---- The command palette ----

	let places = null;

	// rank says how well a text answers what was typed: the characters in
	// order, the closer together and the nearer the start the better; -1
	// when they are not all there.
	const rank = (typed, text) => {
		const hay = text.toLocaleLowerCase();
		let score = 0;
		let from = 0;
		let last = -1;
		for (const letter of typed) {
			const at = hay.indexOf(letter, from);
			if (at < 0) {
				return -1;
			}
			score += at === last + 1 ? 3 : 1;
			if (at === 0 || /[\s\-_/.]/.test(hay[at - 1])) {
				score += 2;
			}
			last = at;
			from = at + 1;
		}
		return score - hay.length / 1000;
	};

	const showPalette = async () => {
		const input = el('input', {
			type: 'text', id: 'palette-input', role: 'combobox', autocomplete: 'off', spellcheck: 'false',
			'aria-expanded': 'true', 'aria-controls': 'palette-list', 'aria-autocomplete': 'list',
			'aria-describedby': 'palette-hint',
		});
		const list = el('ul', { id: 'palette-list', role: 'listbox', 'aria-label': t('js.palette') });
		const status = el('p', { class: 'muted', role: 'status' });
		const box = dialog(t('js.palette'),
			el('label', { for: 'palette-input', id: 'palette-hint' }, t('js.palette.hint')), input, list, status);
		input.focus();

		const commands = (config.actions || []).map((action) => ({
			name: action.name, kind: t('js.palette.action'), key: action.key && allowed(action.key) ? action.key : '',
			run: () => run(action.id),
		}));
		let offered = [];
		let active = 0;

		const mark = () => {
			list.querySelectorAll('li').forEach((item, i) => item.setAttribute('aria-selected', String(i === active)));
			const item = list.children[active];
			if (item) {
				input.setAttribute('aria-activedescendant', item.id);
				item.scrollIntoView({ block: 'nearest' });
			} else {
				input.removeAttribute('aria-activedescendant');
			}
		};
		const offer = () => {
			const typed = input.value.trim().toLocaleLowerCase();
			const all = commands.concat((places || []).map((place) => ({
				name: place.name, kind: place.kind, run: () => go(place.url),
			})));
			offered = all
				.map((item, order) => ({ item, order, score: typed ? rank(typed, item.name) : 0 }))
				.filter((one) => one.score >= 0)
				.sort((a, b) => b.score - a.score || a.order - b.order)
				.slice(0, 50)
				.map((one) => one.item);
			active = 0;
			list.replaceChildren(...offered.map((item, i) => {
				const option = el('li', { role: 'option', id: `palette-option-${i}` },
					el('span', { class: 'palette-name' }, item.name), el('span', { class: 'muted' }, item.kind));
				if (item.key) {
					option.append(el('kbd', null, item.key));
				}
				option.addEventListener('click', () => choose(i));
				return option;
			}));
			status.textContent = offered.length ? '' : t('js.palette.empty');
			mark();
		};
		const choose = (i) => {
			const item = offered[i];
			if (item) {
				box.close();
				item.run();
			}
		};
		input.addEventListener('input', offer);
		input.addEventListener('keydown', (event) => {
			if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
				event.preventDefault();
				if (offered.length) {
					active = (active + (event.key === 'ArrowDown' ? 1 : offered.length - 1)) % offered.length;
					mark();
				}
			} else if (event.key === 'Enter') {
				event.preventDefault();
				choose(active);
			}
		});
		offer();
		if (!places && urls.palette) {
			try {
				const response = await ask(urls.palette);
				places = response.ok ? await response.json() : [];
			} catch {
				places = [];
			}
			if (box.isConnected) {
				offer();
			}
		}
	};

	// ---- Keys ----

	// What the keys of a keyboard give on the US layout, for layouts whose
	// characters no key of freshgo is made of: plain and with Shift.
	const usLayout = {
		Slash: '/?', Semicolon: ';:', Comma: ',<', Period: '.>', Minus: '-_', Equal: '=+', BracketLeft: '[{',
		BracketRight: ']}', Quote: '\'"', Backquote: '`~', Backslash: '\\|',
		Digit0: '0)', Digit1: '1!', Digit2: '2@', Digit3: '3#', Digit4: '4$', Digit5: '5%', Digit6: '6^', Digit7: '7&',
		Digit8: '8*', Digit9: '9(',
	};

	// stroke names the key of an event the way bindings are spelled.
	const stroke = (event) => {
		let key = event.key;
		if (key === ' ') {
			key = 'Space';
		} else if (key.length === 1 && key.charCodeAt(0) > 127) {
			if (/^Key[A-Z]$/.test(event.code)) {
				key = event.shiftKey ? event.code[3] : event.code[3].toLowerCase();
			} else if (usLayout[event.code]) {
				key = usLayout[event.code][event.shiftKey ? 1 : 0];
			}
		}
		const modifiers = (event.ctrlKey ? 'Ctrl+' : '') + (event.altKey ? 'Alt+' : '') + (event.metaKey ? 'Meta+' : '');
		if (key.length === 1) {
			return modifiers + (modifiers ? key.toLowerCase() : key);
		}
		return modifiers + (event.shiftKey ? 'Shift+' : '') + key;
	};

	const isSingle = (one) => !/^(Ctrl|Alt|Meta)\+/.test(one) && (one.length === 1 || one === 'Space');

	// allowed is false for a binding of characters pressed alone when the
	// reader has turned those off.
	function allowed(binding) {
		return config.singleKeys || !binding.split(' ').every(isSingle);
	}

	const prefixes = () => new Set(Object.keys(keys).filter((binding) => binding.includes(' ')).map((binding) => binding.split(' ')[0]));
	let pending = '';
	let pendingTimer = 0;

	// run does an action by its name.
	function run(id) {
		const entry = () => current || listed()[0];
		switch (id) {
		case 'next': return move(1, true, false);
		case 'prev': return move(-1, true, false);
		case 'next-unread': return move(1, true, true);
		case 'skip-next': return move(1, false, false);
		case 'skip-prev': return move(-1, false, false);
		case 'toggle': return entry() && toggle(entry());
		case 'page': {
			if (current && isOpen(current) && current.getBoundingClientRect().bottom > window.innerHeight) {
				return window.scrollBy(0, window.innerHeight * 0.85);
			}
			return move(1, true, false);
		}
		case 'original': {
			const link = current && current.querySelector('.entry-actions a.original');
			return link && window.open(link.href, '_blank', 'noopener');
		}
		case 'fulltext': return current && act(current, 'fulltext');
		case 'translate': {
			const form = current && current.querySelector('form.entry-action[action$="/translate"]');
			return form && submit(form, current);
		}
		case 'summarise': return current && act(current, 'summary');
		case 'read': return current && act(current, 'read');
		case 'star': return current && act(current, 'star');
		case 'labels': return current && current.querySelector('form.entry-action') && showLabels(current);
		case 'share': return current && share(current);
		case 'linkding': return current && save(current);
		case 'mark-all': return confirmMarkAll();
		case 'more': return loadMore();
		case 'refresh': {
			// The form that has the feeds fetched, where the page has one.
			const form = document.querySelector('form.refresh');
			return form ? form.requestSubmit() : location.reload();
		}
		case 'search': {
			const search = document.getElementById('q');
			if (search) {
				// The field may be folded away on a narrow screen.
				const fold = document.querySelector('.filters-toggle');
				if (fold) {
					fold.setAttribute('aria-expanded', 'true');
				}
				search.focus();
				search.select();
			}
			return undefined;
		}
		case 'next-node': return goNode(1, false);
		case 'prev-node': return goNode(-1, false);
		case 'unread-node': return goNode(1, true);
		case 'tree': {
			const fold = tree && tree.querySelector('details');
			if (fold) {
				fold.open = !fold.open;
				fold.querySelector('summary').focus();
			}
			return undefined;
		}
		case 'go-unread': return go(urls.unread);
		case 'go-all': return go(urls.all);
		case 'go-starred': return go(urls.starred);
		case 'go-keys': return go(urls.keys);
		case 'go-subscriptions': return go(urls.subscriptions);
		case 'add-feed': return go(urls.add);
		case 'palette': return showPalette();
		case 'help': return showHelp();
		default: return undefined;
		}
	}

	document.addEventListener('keydown', (event) => {
		// A modifier going down is part of the key that follows it.
		if (event.defaultPrevented || event.isComposing || ['Shift', 'Control', 'Alt', 'Meta', 'AltGraph', 'CapsLock'].includes(event.key)) {
			return;
		}
		const one = stroke(event);
		const inDialog = document.querySelector('dialog[open]');
		if (one === 'Ctrl+k' || one === 'Meta+k') {
			event.preventDefault();
			if (!inDialog) {
				showPalette();
			}
			return;
		}
		if (inDialog) {
			return;
		}
		const target = event.target;
		const typing = target.closest('input, textarea, select, [contenteditable]');
		if (event.key === 'Escape') {
			// Out of a field or a menu, back to the entry being read.
			const menu = target.closest('details.menu[open], #tree > details[open]');
			if (menu) {
				menu.open = false;
				menu.querySelector('summary').focus();
			} else if (typing) {
				(current || document.getElementById('content')).focus({ preventScroll: true });
			}
			return;
		}
		if (typing) {
			return;
		}
		if (event.key === 'Enter') {
			if (target.matches('article.entry')) {
				event.preventDefault();
				toggle(target);
			}
			return;
		}
		// Space presses the button, the link or the summary it is on.
		if (one === 'Space' && target.closest('button, a, summary')) {
			return;
		}
		const binding = pending ? `${pending} ${one}` : one;
		clearTimeout(pendingTimer);
		pending = '';
		const id = keys[binding];
		if (id && allowed(binding)) {
			event.preventDefault();
			run(id);
		} else if (!binding.includes(' ') && prefixes().has(one) && allowed(`${one} x`)) {
			event.preventDefault();
			pending = one;
			pendingTimer = setTimeout(() => { pending = ''; }, 1500);
		}
	});
})();
