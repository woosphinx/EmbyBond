'use strict';
'require view';

function adminURL() {
	var host = window.location.hostname || '192.168.3.1';
	var scheme = window.location.protocol === 'https:' ? 'https:' : 'http:';

	if (host.indexOf(':') !== -1 && host.charAt(0) !== '[')
		host = '[' + host + ']';

	return scheme + '//' + host + ':8099/';
}

return view.extend({
	render: function() {
		var url = adminURL();

		window.setTimeout(function() {
			window.location.replace(url);
		}, 80);

		return E('div', { 'class': 'cbi-section' }, [
			E('h2', {}, 'EmbyBond'),
			E('p', {}, '正在进入 EmbyBond 管理面板…'),
			E('p', {}, [
				E('a', { 'href': url, 'target': '_self' }, url)
			]),
			E('p', { 'class': 'cbi-section-descr' }, '管理面板使用独立管理员密码；如果没有自动跳转，请点击上方链接。')
		]);
	}
});