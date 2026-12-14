import 'dart:async';
import 'dart:convert';

import 'package:flutter/services.dart';
import 'package:intl/intl.dart';
import 'package:material_ui/material_ui.dart';

import 'l10n/generated/app_localizations.dart';
import 'l10n/transfer_errors.dart';

const _canvas = Color(0xffedf9f6);
const _graphite = Color(0xff14252d);
const _mint = Color(0xffbff6e9);
const _softMint = Color(0xffd2f6ed);
const _muted = Color(0xff3f5b5a);
const _divider = Color(0xffc7dfd9);
const _brandMark = 'design/icon-concepts/04-qr.png';

void main() => runApp(const LiteDropApp());

class LiteDropApp extends StatelessWidget {
  const LiteDropApp({super.key});

  @override
  Widget build(BuildContext context) => MaterialApp(
    title: 'LiteDrop',
    debugShowCheckedModeBanner: false,
    supportedLocales: AppLocalizations.supportedLocales,
    localizationsDelegates: const [
      AppLocalizations.delegate,
      ...GlobalMaterialLocalizations.delegates,
    ],
    theme: ThemeData(
      useMaterial3: true,
      colorScheme: ColorScheme.fromSeed(seedColor: _mint).copyWith(
        primary: _graphite,
        onPrimary: Colors.white,
        surface: _canvas,
        onSurface: _graphite,
        onSurfaceVariant: _muted,
        outline: _graphite,
        outlineVariant: _divider,
        secondaryContainer: _mint,
        onSecondaryContainer: _graphite,
      ),
      scaffoldBackgroundColor: _canvas,
      dividerColor: _divider,
      filledButtonTheme: FilledButtonThemeData(
        style: FilledButton.styleFrom(
          backgroundColor: _graphite,
          foregroundColor: Colors.white,
          minimumSize: const Size(0, 48),
          padding: const EdgeInsets.symmetric(horizontal: 14, vertical: 12),
          shape: RoundedRectangleBorder(
            borderRadius: BorderRadius.circular(10),
          ),
          textStyle: const TextStyle(fontSize: 16, fontWeight: FontWeight.w700),
        ),
      ),
      outlinedButtonTheme: OutlinedButtonThemeData(
        style: OutlinedButton.styleFrom(
          minimumSize: const Size(0, 48),
          shape: RoundedRectangleBorder(
            borderRadius: BorderRadius.circular(10),
          ),
        ),
      ),
      textButtonTheme: TextButtonThemeData(
        style: TextButton.styleFrom(
          foregroundColor: _graphite,
          textStyle: const TextStyle(fontSize: 15, fontWeight: FontWeight.w700),
        ),
      ),
      inputDecorationTheme: const InputDecorationTheme(
        contentPadding: EdgeInsets.symmetric(horizontal: 14, vertical: 12),
        border: OutlineInputBorder(
          borderRadius: BorderRadius.all(Radius.circular(9)),
        ),
        hintStyle: TextStyle(color: _muted),
      ),
      progressIndicatorTheme: const ProgressIndicatorThemeData(
        color: _graphite,
        linearTrackColor: _mint,
      ),
    ),
    home: const TransferHome(),
  );
}

class TransferHome extends StatefulWidget {
  const TransferHome({super.key});

  @override
  State<TransferHome> createState() => _TransferHomeState();
}

class _TransferHomeState extends State<TransferHome> {
  static const _actions = MethodChannel('litedrop/actions');
  static const _events = EventChannel('litedrop/state');
  static const _ui = MethodChannel('litedrop/ui');
  final _code = TextEditingController();
  final _relay = TextEditingController();
  late final StreamSubscription<dynamic> _subscription;
  Map<String, dynamic> _status = const {'phase': 'idle'};
  Map<String, dynamic>? _file;
  Map<String, dynamic>? _source;
  Uri? _web;
  bool _sending = false;
  bool _busy = false;
  String _mode = 'auto';
  String? _error;
  DateTime? _lastProgress;
  double _speed = 0;

  AppLocalizations get _strings => AppLocalizations.of(context);
  String get _phase => _status['phase'] as String? ?? 'idle';
  bool get _hasTransfer => _phase != 'idle';
  bool get _active =>
      _hasTransfer &&
      !const {'ready', 'saved', 'error', 'canceled'}.contains(_phase);

  @override
  void initState() {
    super.initState();
    _subscription = _events.receiveBroadcastStream().listen(
      (data) {
        if (data is! Map || !mounted) return;
        final next = Map<String, dynamic>.from(data);
        final now = DateTime.now();
        final done = next['done'] as num? ?? 0;
        final previous = _status['done'] as num? ?? 0;
        if (next['phase'] == _phase &&
            _lastProgress != null &&
            done > previous) {
          final seconds = now.difference(_lastProgress!).inMilliseconds / 1000;
          if (seconds > 0) _speed = (done - previous) / seconds;
        } else if (next['phase'] != _phase) {
          _speed = 0;
        }
        _lastProgress = now;
        setState(() => _status = next);
      },
      onError: (Object error) {
        if (error is! MissingPluginException && mounted) {
          setState(() => _error = 'statusUnavailable');
        }
      },
    );
    _ui.setMethodCallHandler((call) async {
      if (call.method == 'share') _applyShared(call.arguments);
    });
    unawaited(
      _actions
          .invokeMethod<Map<Object?, Object?>>('getShared')
          .then(_applyShared),
    );
  }

  // Files shared from another app, like Total Commander's "Send" menu.
  void _applyShared(Object? share) {
    if (share is! Map || !mounted) return;
    setState(() {
      _source = Map<String, dynamic>.from(share);
      _sending = true;
    });
  }

  @override
  void dispose() {
    unawaited(_subscription.cancel());
    _ui.setMethodCallHandler(null);
    _code.dispose();
    _relay.dispose();
    super.dispose();
  }

  Future<void> _perform(Future<void> Function() task) async {
    if (_busy) return;
    setState(() {
      _busy = true;
      _error = null;
    });
    try {
      await task();
    } on PlatformException catch (error) {
      if (mounted) {
        setState(() => _error = error.code);
      }
    } on MissingPluginException {
      if (mounted) setState(() => _error = 'androidOnly');
    } finally {
      if (mounted) setState(() => _busy = false);
    }
  }

  Future<void> _inspect(String value) async {
    final trimmed = value.trim();
    if (!mounted || trimmed.isEmpty) return;
    final uri = Uri.tryParse(trimmed);
    setState(() {
      _file = null;
      _web =
          uri != null &&
              (uri.scheme == 'http' || uri.scheme == 'https') &&
              uri.host.isNotEmpty &&
              uri.userInfo.isEmpty
          ? uri
          : null;
    });
    if (_web != null) return;
    final info = await _actions.invokeMapMethod<String, dynamic>('inspect', {
      'token': trimmed,
    });
    if (mounted) setState(() => _file = info);
  }

  Future<void> _scan() => _perform(() async {
    final value = await _actions.invokeMethod<String>('scan');
    if (value != null && mounted) await _inspect(value);
  });

  Future<void> _pick(bool directory) => _perform(() async {
    final picked = await _actions.invokeMapMethod<String, dynamic>(
      directory ? 'pickDirectory' : 'pickFile',
    );
    if (picked != null && mounted) setState(() => _source = picked);
  });

  Future<void> _invoke(String method, [Map<String, dynamic>? data]) =>
      _perform(() async => _actions.invokeMethod<void>(method, data));

  Future<void> _copy(String code) async {
    await Clipboard.setData(ClipboardData(text: code));
    if (mounted) {
      ScaffoldMessenger.of(context)
          .showSnackBar(SnackBar(content: Text(_strings.codeCopied)));
    }
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final darkSystem =
        MediaQuery.platformBrightnessOf(context) == Brightness.dark;
    final navigationColor = darkSystem ? _graphite : _canvas;
    return AnnotatedRegion<SystemUiOverlayStyle>(
      value: SystemUiOverlayStyle(
        statusBarColor: Colors.transparent,
        statusBarIconBrightness: Brightness.dark,
        statusBarBrightness: Brightness.light,
        systemNavigationBarColor: navigationColor,
        systemNavigationBarDividerColor: navigationColor,
        systemNavigationBarIconBrightness: darkSystem
            ? Brightness.light
            : Brightness.dark,
        systemNavigationBarContrastEnforced: false,
      ),
      child: Scaffold(
        body: SafeArea(
          child: Center(
            child: ConstrainedBox(
              constraints: const BoxConstraints(maxWidth: 540),
              child: ListView(
                padding: const EdgeInsets.fromLTRB(20, 24, 20, 32),
                children: [
                  Row(
                    children: [
                      ClipRRect(
                        borderRadius: BorderRadius.circular(10),
                        child: SizedBox.square(
                          dimension: 54,
                          child: Transform.scale(
                            scale: 1.24,
                            child: Image.asset(
                              _brandMark,
                              fit: BoxFit.cover,
                              cacheWidth: 216,
                              excludeFromSemantics: true,
                            ),
                          ),
                        ),
                      ),
                      const SizedBox(width: 13),
                      Flexible(
                        child: Text(
                          'LiteDrop',
                          style: theme.textTheme.headlineSmall?.copyWith(
                            fontSize: 27,
                            fontWeight: FontWeight.w800,
                          ),
                        ),
                      ),
                    ],
                  ),
                  const SizedBox(height: 20),
                  if (!_hasTransfer) ...[
                    _TransferTabs(
                      sending: _sending,
                      onChanged: _busy
                          ? null
                          : (sending) => setState(() {
                              _sending = sending;
                              _error = null;
                            }),
                    ),
                    const SizedBox(height: 15),
                    const Divider(height: 1),
                    const SizedBox(height: 20),
                    if (_sending) _sendPane() else _receivePane(),
                  ] else
                    _transferPane(),
                  if (_busy) ...[
                    const SizedBox(height: 16),
                    const LinearProgressIndicator(),
                  ],
                  if (_error case final error?) ...[
                    const SizedBox(height: 16),
                    Text(
                      _strings.errorMessage(error),
                      style: TextStyle(color: theme.colorScheme.error),
                    ),
                  ],
                ],
              ),
            ),
          ),
        ),
      ),
    );
  }

  Widget _receivePane() => Column(
    crossAxisAlignment: CrossAxisAlignment.stretch,
    children: [
      _PageHeading(_strings.receiveFromComputer),
      if (_web case final uri?) ...[
        _Panel(
          icon: Icons.public_rounded,
          heading: _strings.webLink,
          body: uri.origin,
          child: FilledButton.icon(
            onPressed: _busy
                ? null
                : () => _invoke('openWeb', {'url': uri.toString()}),
            icon: const Icon(Icons.open_in_new_rounded),
            label: Text(_strings.openBrowser),
          ),
        ),
        const SizedBox(height: 16),
      ],
      if (_file case final file?) ...[
        _Panel(
          icon: file['directory'] == true
              ? Icons.folder_rounded
              : Icons.insert_drive_file_rounded,
          heading: file['name'] as String,
          body: _formatBytes(file['size'] as num? ?? 0),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              ExpansionTile(
                tilePadding: EdgeInsets.zero,
                title: Text(_strings.connectionMethod),
                children: [
                  DropdownButton<String>(
                    isExpanded: true,
                    value: _mode,
                    items: [
                      DropdownMenuItem(
                        value: 'auto',
                        child: Text(_strings.automatic),
                      ),
                      DropdownMenuItem(
                        value: 'direct',
                        child: Text(_strings.directConnection),
                      ),
                      DropdownMenuItem(
                        value: 'reverse',
                        child: Text(_strings.reverseConnection),
                      ),
                      const DropdownMenuItem(
                        value: 'ice',
                        child: Text('ICE/KCP'),
                      ),
                      const DropdownMenuItem(
                        value: 'punch',
                        child: Text('TCP punch'),
                      ),
                      DropdownMenuItem(
                        value: 'syncthing',
                        child: Text(_strings.syncthingRelay),
                      ),
                      DropdownMenuItem(
                        value: 'litedrop',
                        child: Text(_strings.liteDropRelay),
                      ),
                    ],
                    onChanged: _busy
                        ? null
                        : (value) => setState(() => _mode = value ?? 'auto'),
                  ),
                ],
              ),
              FilledButton.icon(
                onPressed: _busy
                    ? null
                    : () => _invoke('receive', {...file, 'mode': _mode}),
                icon: const Icon(Icons.download_rounded),
                label: Text(
                  file['directory'] == true
                      ? _strings.receiveFolder
                      : _strings.receiveFile,
                ),
              ),
            ],
          ),
        ),
        const SizedBox(height: 16),
      ],
      Material(
        color: _mint,
        borderRadius: BorderRadius.circular(18),
        child: Padding(
          padding: const EdgeInsets.symmetric(horizontal: 20, vertical: 16),
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              const Center(
                child: Icon(
                  Icons.crop_free_rounded,
                  size: 120,
                  color: _graphite,
                ),
              ),
              const SizedBox(height: 12),
              FilledButton(
                onPressed: _busy ? null : _scan,
                child: Text(_strings.scanQr),
              ),
            ],
          ),
        ),
      ),
      const SizedBox(height: 20),
      TextField(
        controller: _code,
        decoration: InputDecoration(
          labelText: _strings.liteDropCode,
          hintText: _strings.shortOrLongCode,
          suffixIcon: IconButton(
            tooltip: _strings.pasteCode,
            onPressed: _busy
                ? null
                : () async {
                    final data = await Clipboard.getData(Clipboard.kTextPlain);
                    if (mounted && data?.text != null) _code.text = data!.text!;
                  },
            icon: const Icon(Icons.content_paste_rounded),
          ),
        ),
        maxLines: 2,
        minLines: 1,
        autocorrect: false,
        enableSuggestions: false,
      ),
      const SizedBox(height: 4),
      Center(
        child: TextButton(
          onPressed: _busy ? null : () => _perform(() => _inspect(_code.text)),
          child: Text(_strings.checkCode),
        ),
      ),
    ],
  );

  Widget _sendPane() {
    final source = _source;
    final size = source?['size'] as num? ?? -1;
    final sharedFiles = (source?['files'] as List?)?.cast<String>() ?? const <String>[];
    final pickerStyle = FilledButton.styleFrom(
      backgroundColor: _softMint,
      foregroundColor: _graphite,
      padding: const EdgeInsets.symmetric(horizontal: 8, vertical: 12),
      textStyle: const TextStyle(fontSize: 15, fontWeight: FontWeight.w700),
    );
    return Column(
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        _PageHeading(_strings.sendToComputer),
        _FileCard(
          icon: source?['directory'] == true
              ? Icons.folder_rounded
              : Icons.insert_drive_file_rounded,
          name: source?['name'] as String? ?? _strings.selectSource,
          size: size < 0 ? null : _formatBytes(size),
        ),
        if (sharedFiles.length > 1) ...[
          const SizedBox(height: 8),
          for (final name in sharedFiles.take(4))
            Text(
              name,
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: Theme.of(context).textTheme.bodySmall,
            ),
          if (sharedFiles.length > 4)
            Text(
              '+${sharedFiles.length - 4}',
              style: Theme.of(context).textTheme.bodySmall,
            ),
        ],
        const SizedBox(height: 18),
        Row(
          children: [
            Expanded(
              child: FilledButton(
                style: pickerStyle,
                onPressed: _busy ? null : () => _pick(false),
                child: Text(_strings.selectFile, textAlign: TextAlign.center),
              ),
            ),
            const SizedBox(width: 8),
            Expanded(
              child: FilledButton(
                style: pickerStyle,
                onPressed: _busy ? null : () => _pick(true),
                child: Text(_strings.selectFolder, textAlign: TextAlign.center),
              ),
            ),
          ],
        ),
        const SizedBox(height: 22),
        FilledButton(
          onPressed: _busy || source == null
              ? null
              : () => _invoke('send', {'relay': _relay.text.trim()}),
          child: Text(_strings.startSharing),
        ),
        if (source != null) ...[
          const SizedBox(height: 10),
          ExpansionTile(
            title: Text(_strings.liteDropRelay),
            tilePadding: EdgeInsets.zero,
            children: [
              TextField(
                controller: _relay,
                decoration: InputDecoration(
                  labelText: _strings.relayAddress,
                  hintText: _strings.hostPort,
                ),
                autocorrect: false,
              ),
            ],
          ),
        ],
      ],
    );
  }

  Widget _transferPane() {
    final strings = _strings;
    final name = _status['name'] as String? ?? strings.transfer;
    final kind = _status['kind'];
    final stopping = _phase == 'stopping';
    final done = _status['done'] as num? ?? 0;
    final total = _status['total'] as num? ?? 0;
    final route = switch (_status['route']) {
      'direct' => strings.directConnection,
      'reverse' => strings.reverseConnection,
      'ice' => 'ICE/KCP',
      'punch' => 'TCP punch',
      'syncthing' => strings.syncthingRelay,
      'litedrop' => strings.liteDropRelay,
      _ => null,
    };
    final heading = switch (_phase) {
      'connecting' => strings.connecting,
      'retry' => strings.retrying,
      'sharing' => strings.waitingRecipient,
      'sending' => strings.sending,
      'receiving' => strings.receiving,
      'waitingHash' => strings.waitingChecksum,
      'verifying' => strings.verifyingChecksum,
      'ready' => strings.readyToSave,
      'saving' => strings.saving,
      'saved' => strings.saved,
      'stopping' =>
        kind == 'send' ? strings.stoppingShare : strings.stoppingTransfer,
      'canceled' =>
        kind == 'send' ? strings.shareStopped : strings.transferStopped,
      'error' => strings.transferError,
      _ => strings.preparing,
    };
    final displayProgress = const {
      'receiving',
      'sending',
      'saving',
      'waitingHash',
      'preparing',
    }.contains(_phase);
    final progress = (total > 0 && displayProgress)
        ? (done / total).clamp(0, 1).toDouble()
        : null;
    final messageCode = _status['messageCode'] as String?;
    final reverseStatus = switch (_status['reverseStatus']) {
      'trying' => strings.reverseTrying,
      'connected' => strings.reverseConnected,
      'unreachable' => strings.reverseUnreachable,
      'noAddresses' => strings.reverseNoAddresses,
      'relayWithoutRequest' => strings.reverseNoRequest,
      'relay' => strings.reverseRelay,
      _ => null,
    };
    return Column(
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        _Panel(
          icon: _phase == 'saved' || _phase == 'ready'
              ? Icons.check_circle_outline_rounded
              : Icons.swap_vert_rounded,
          heading: heading,
          body: name,
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              if (_active && _phase != 'sharing') ...[
                LinearProgressIndicator(
                  value: progress,
                  minHeight: 6,
                  borderRadius: BorderRadius.circular(8),
                ),
                const SizedBox(height: 10),
              ],
              if (progress != null)
                Text(
                  [
                    strings.progressAmount(
                      _formatBytes(done),
                      _formatBytes(total),
                    ),
                    if (_speed > 0)
                      strings.speedPerSecond(_formatBytes(_speed)),
                  ].join('  ·  '),
                ),
              if (route != null && _active && !stopping) Text(route),
              if (kind == 'send' &&
                  _status['route'] != 'ice' &&
                  _status['route'] != 'punch' &&
                  reverseStatus != null &&
                  _active &&
                  !stopping)
                Text(reverseStatus),
              if (messageCode != null)
                Padding(
                  padding: const EdgeInsets.only(top: 8),
                  child: Text(strings.errorMessage(messageCode)),
                ),
              if (_active && !stopping) ...[
                const SizedBox(height: 12),
                OutlinedButton.icon(
                  onPressed: _busy ? null : () => _invoke('cancel'),
                  icon: const Icon(Icons.stop_rounded),
                  label: Text(
                    kind == 'send' ? strings.stopSharing : strings.stop,
                  ),
                ),
              ],
              if (_phase == 'ready')
                FilledButton.icon(
                  onPressed: _busy ? null : () => _invoke('save'),
                  icon: const Icon(Icons.save_alt_rounded),
                  label: Text(strings.saveAs),
                ),
              if (_phase == 'saved')
                FilledButton.icon(
                  onPressed: _busy ? null : () => _invoke('openSaved'),
                  icon: const Icon(Icons.open_in_new_rounded),
                  label: Text(strings.open),
                ),
              if ((_phase == 'error' || _phase == 'canceled') &&
                  kind == 'receive' &&
                  _file != null)
                FilledButton(
                  onPressed: _busy
                      ? null
                      : () => _invoke('receive', {..._file!, 'mode': _mode}),
                  child: Text(strings.resumeReceiving),
                ),
              if (!_active)
                TextButton(
                  onPressed: _busy ? null : () => _invoke('clear'),
                  child: Text(strings.backToStart),
                ),
            ],
          ),
        ),
        if (_status['longCode'] case final String longCode
            when _active && !stopping && kind == 'send') ...[
          const SizedBox(height: 16),
          _sharePane(longCode),
        ],
      ],
    );
  }

  Widget _sharePane(String longCode) {
    final strings = _strings;
    final shortCode = _status['shortCode'] as String?;
    final qr = _status['qr'] as String?;
    return _Panel(
      icon: Icons.qr_code_rounded,
      heading: strings.recipientCode,
      body: strings.receiveCommand,
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          if (qr != null)
            Padding(
              padding: const EdgeInsets.only(bottom: 12),
              child: Center(
                child: ClipRRect(
                  borderRadius: BorderRadius.circular(12),
                  child: Image.memory(
                    base64Decode(qr),
                    width: 176,
                    height: 176,
                    semanticLabel: strings.liteDropQr,
                  ),
                ),
              ),
            ),
          if (shortCode != null)
            SelectableText(
              shortCode,
              textAlign: TextAlign.center,
              style: Theme.of(context).textTheme.titleLarge,
            ),
          if (shortCode == null)
            Text(
              _status['shortUnavailable'] == true
                  ? strings.shortCodeUnavailable
                  : strings.publishingShortCode,
            ),
          const SizedBox(height: 8),
          Wrap(
            alignment: WrapAlignment.center,
            spacing: 8,
            children: [
              if (shortCode != null)
                TextButton.icon(
                  onPressed: () => _copy(shortCode),
                  icon: const Icon(Icons.copy_rounded),
                  label: Text(strings.copyCode),
                ),
              TextButton(
                onPressed: () => _copy(longCode),
                child: Text(strings.copyLongCode),
              ),
              TextButton.icon(
                onPressed: _busy
                    ? null
                    : () => _invoke('share', {'text': shortCode ?? longCode}),
                icon: const Icon(Icons.share_rounded),
                label: Text(strings.share),
              ),
            ],
          ),
        ],
      ),
    );
  }

  String _formatBytes(num bytes) {
    final strings = _strings;
    final (divisor, unit) = switch (bytes) {
      < 1024 => (1, strings.unitByte),
      < 1024 * 1024 => (1024, strings.unitKib),
      < 1024 * 1024 * 1024 => (1024 * 1024, strings.unitMib),
      _ => (1024 * 1024 * 1024, strings.unitGib),
    };
    final number = NumberFormat.decimalPatternDigits(
      locale: strings.localeName,
      decimalDigits: divisor == 1 ? 0 : 1,
    ).format(bytes / divisor);
    return '$number $unit';
  }
}

class _TransferTabs extends StatelessWidget {
  const _TransferTabs({required this.sending, required this.onChanged});

  final bool sending;
  final ValueChanged<bool>? onChanged;

  @override
  Widget build(BuildContext context) {
    final strings = AppLocalizations.of(context);
    Widget tab(bool send, String label) {
      final selected = send == sending;
      final background = selected ? _graphite : _mint;
      final foreground = selected ? Colors.white : _graphite;
      return Expanded(
        child: Semantics(
          selected: selected,
          child: FilledButton(
            onPressed: onChanged == null ? null : () => onChanged!(send),
            style: FilledButton.styleFrom(
              backgroundColor: background,
              foregroundColor: foreground,
              disabledBackgroundColor: background,
              disabledForegroundColor: foreground,
              padding: const EdgeInsets.symmetric(horizontal: 8, vertical: 12),
            ),
            child: Text(label, textAlign: TextAlign.center),
          ),
        ),
      );
    }

    return Material(
      color: _mint,
      borderRadius: BorderRadius.circular(10),
      clipBehavior: Clip.antiAlias,
      child: Row(
        children: [tab(false, strings.receiveTab), tab(true, strings.sendTab)],
      ),
    );
  }
}

class _PageHeading extends StatelessWidget {
  const _PageHeading(this.text);

  final String text;

  @override
  Widget build(BuildContext context) => Padding(
    padding: const EdgeInsets.only(bottom: 18),
    child: Semantics(
      header: true,
      child: Text(
        text,
        style: Theme.of(context).textTheme.headlineSmall
            ?.copyWith(fontWeight: FontWeight.w800, height: 1.16),
      ),
    ),
  );
}

class _FileCard extends StatelessWidget {
  const _FileCard({required this.icon, required this.name, this.size});

  final IconData icon;
  final String name;
  final String? size;

  @override
  Widget build(BuildContext context) => Material(
    color: _mint,
    borderRadius: BorderRadius.circular(18),
    child: Padding(
      padding: const EdgeInsets.symmetric(horizontal: 18, vertical: 19),
      child: Row(
        children: [
          Icon(icon, size: 46, color: _graphite),
          Container(
            width: 1,
            height: 48,
            color: _divider,
            margin: const EdgeInsets.symmetric(horizontal: 14),
          ),
          Expanded(
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Text(
                  name,
                  style: Theme.of(context).textTheme.titleLarge
                      ?.copyWith(fontSize: 20, fontWeight: FontWeight.w700),
                ),
                if (size case final value?) ...[
                  const SizedBox(height: 4),
                  Text(value, style: const TextStyle(color: _muted)),
                ],
              ],
            ),
          ),
        ],
      ),
    ),
  );
}

class _Panel extends StatelessWidget {
  const _Panel({
    required this.icon,
    required this.heading,
    this.body,
    required this.child,
  });

  final IconData icon;
  final String heading;
  final String? body;
  final Widget child;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Material(
      color: _softMint,
      shape: RoundedRectangleBorder(borderRadius: BorderRadius.circular(18)),
      child: Padding(
        padding: const EdgeInsets.all(18),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            Align(
              alignment: Alignment.centerLeft,
              child: Icon(icon, size: 30, color: theme.colorScheme.primary),
            ),
            const SizedBox(height: 12),
            Text(
              heading,
              style: theme.textTheme.headlineSmall?.copyWith(
                fontWeight: FontWeight.w600,
              ),
            ),
            if (body case final value?) ...[
              const SizedBox(height: 7),
              Text(
                value,
                style: TextStyle(color: theme.colorScheme.onSurfaceVariant),
              ),
            ],
            const SizedBox(height: 16),
            child,
          ],
        ),
      ),
    );
  }
}
