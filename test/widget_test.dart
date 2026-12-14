import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:litedrop_android/main.dart';
import 'package:material_ui/material_ui.dart';

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();
  const actions = MethodChannel('litedrop/actions');
  final messenger =
      TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;

  setUp(() {
    TestWidgetsFlutterBinding.instance.platformDispatcher.localesTestValue =
        const [Locale('ru', 'RU')];
    messenger.setMockMethodCallHandler(
      const MethodChannel('litedrop/state'),
      (call) async => null,
    );
  });

  tearDown(() {
    TestWidgetsFlutterBinding.instance.platformDispatcher
        .clearLocalesTestValue();
    messenger.setMockMethodCallHandler(actions, null);
    messenger.setMockMethodCallHandler(
      const MethodChannel('litedrop/state'),
      null,
    );
  });

  testWidgets('QR with a short token asks the native core to resolve it', (
    tester,
  ) async {
    messenger.setMockMethodCallHandler(actions, (call) async {
      if (call.method == 'scan') return '80682-7M176-T4B73-98610';
      if (call.method == 'getShared') return null;
      expect(call.method, 'inspect');
      expect(call.arguments['token'], '80682-7M176-T4B73-98610');
      return {
        'name': 'пример.txt',
        'size': 27,
        'directory': false,
        'token': 'canonical',
      };
    });

    await tester.pumpWidget(const LiteDropApp());
    await tester.tap(find.text('Сканировать QR'));
    await tester.pumpAndSettle();
    expect(find.text('пример.txt'), findsOneWidget);
    expect(find.text('Получить файл'), findsOneWidget);
  });

  testWidgets(
    'HTTP QR waits for a separate action before opening the browser',
    (tester) async {
      final calls = <String>[];
      messenger.setMockMethodCallHandler(actions, (call) async {
        if (call.method == 'getShared') return null;
        calls.add(call.method);
        return call.method == 'scan' ? 'http://192.0.2.1:8080/EXAMPLE/' : null;
      });

      await tester.pumpWidget(const LiteDropApp());
      await tester.tap(find.text('Сканировать QR'));
      await tester.pumpAndSettle();
      expect(calls, ['scan']);
      final open = find.widgetWithText(FilledButton, 'Открыть в браузере');
      await tester.ensureVisible(open);
      await tester.pumpAndSettle();
      await tester.tap(open);
      await tester.pumpAndSettle();
      expect(calls, ['scan', 'openWeb']);
    },
  );

  testWidgets('The send screen selects files and folders on a narrow phone', (
    tester,
  ) async {
    await tester.binding.setSurfaceSize(const Size(320, 640));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    final calls = <String>[];
    messenger.setMockMethodCallHandler(actions, (call) async {
      if (call.method == 'getShared') return null;
      calls.add(call.method);
      return switch (call.method) {
        'pickFile' => {
          'name': 'Архив.zip',
          'directory': false,
          'size': 25 << 20,
        },
        'pickDirectory' => {'name': 'Документы', 'directory': true, 'size': -1},
        'send' => null,
        _ => throw StateError('Unexpected method: ${call.method}'),
      };
    });

    await tester.pumpWidget(const LiteDropApp());
    await tester.tap(find.text('Отправить'));
    await tester.pumpAndSettle();
    final start = find.widgetWithText(FilledButton, 'Начать раздачу');
    expect(tester.widget<FilledButton>(start).onPressed, isNull);

    await tester.tap(find.text('Выбрать файл'));
    await tester.pumpAndSettle();
    expect(find.text('Архив.zip'), findsOneWidget);
    expect(find.text('25,0 МиБ'), findsOneWidget);

    await tester.tap(find.text('Выбрать папку'));
    await tester.pumpAndSettle();
    expect(find.text('Документы'), findsOneWidget);
    expect(find.text('Архив.zip'), findsNothing);
    await tester.tap(start);
    await tester.pumpAndSettle();
    expect(calls, ['pickFile', 'pickDirectory', 'send']);
  });

  testWidgets('An unsupported system language falls back to English', (
    tester,
  ) async {
    await tester.binding.setSurfaceSize(const Size(380, 720));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    tester.platformDispatcher.localesTestValue = const [Locale('fi', 'FI')];
    String? checkedToken;
    messenger.setMockMethodCallHandler(actions, (call) async {
      if (call.method == 'inspect') {
        checkedToken = call.arguments['token'] as String?;
        throw PlatformException(code: 'invalidToken');
      }
      return null;
    });

    await tester.pumpWidget(const LiteDropApp());
    await tester.enterText(find.byType(TextField), 'bad-code');
    await tester.pumpAndSettle();
    await tester.tap(find.text('Check code'));
    await tester.pumpAndSettle();
    expect(checkedToken, 'bad-code');
    expect(find.text('Invalid LiteDrop code.'), findsOneWidget);
  });

  testWidgets('Changing the system language translates an active transfer', (
    tester,
  ) async {
    await tester.pumpWidget(const LiteDropApp());
    await messenger.handlePlatformMessage(
      'litedrop/state',
      const StandardMethodCodec().encodeSuccessEnvelope({
        'phase': 'error',
        'kind': 'receive',
        'name': 'photo.jpg',
        'messageCode': 'checksumMismatch',
      }),
      (_) {},
    );
    await tester.pumpAndSettle();
    expect(find.text('Контрольная сумма SHA-256 не совпала.'), findsOneWidget);

    tester.platformDispatcher.localesTestValue = const [Locale('zh', 'CN')];
    await tester.pumpAndSettle();
    expect(find.text('传输错误'), findsOneWidget);
    expect(find.text('SHA-256 校验和不匹配。'), findsOneWidget);
    expect(find.text('photo.jpg'), findsOneWidget);
  });

  testWidgets('Stopping hides the share code until the native worker stops', (
    tester,
  ) async {
    final calls = <String>[];
    messenger.setMockMethodCallHandler(actions, (call) async {
      if (call.method == 'getShared') return null;
      calls.add(call.method);
      return null;
    });
    await tester.pumpWidget(const LiteDropApp());

    Future<void> state(String phase) async {
      await messenger.handlePlatformMessage(
        'litedrop/state',
        const StandardMethodCodec().encodeSuccessEnvelope({
          'phase': phase,
          'kind': 'send',
          'name': 'test.txt',
          'longCode': 'test-code',
          'reverseStatus': 'trying',
        }),
        (_) {},
      );
      await tester.pump();
    }

    await state('sharing');
    expect(
      find.text('ПК запросил обратное соединение. Подключаемся…'),
      findsOneWidget,
    );
    await tester.tap(find.text('Остановить раздачу'));
    await tester.pump();
    expect(calls, ['cancel']);

    await state('stopping');
    expect(find.text('Останавливаем раздачу…'), findsOneWidget);
    expect(find.text('Код для получателя'), findsNothing);
    expect(find.text('Остановить раздачу'), findsNothing);

    await state('canceled');
    expect(find.text('Раздача остановлена'), findsOneWidget);
    expect(find.text('К началу'), findsOneWidget);
  });

  testWidgets('A share intent preloads the send tab with the file list', (
    tester,
  ) async {
    final calls = <String>[];
    messenger.setMockMethodCallHandler(actions, (call) async {
      calls.add(call.method);
      return switch (call.method) {
        'getShared' => {
          'name': 'Отчёт.pdf',
          'size': 2048,
          'directory': false,
          'files': ['Отчёт.pdf'],
        },
        'send' => null,
        _ => throw StateError('Unexpected method: ${call.method}'),
      };
    });

    await tester.pumpWidget(const LiteDropApp());
    await tester.pumpAndSettle();
    expect(find.text('Отчёт.pdf'), findsOneWidget);
    expect(find.text('2,0 КиБ'), findsOneWidget);

    await tester.tap(find.widgetWithText(FilledButton, 'Начать раздачу'));
    await tester.pumpAndSettle();
    expect(calls, contains('send'));
  });
}
